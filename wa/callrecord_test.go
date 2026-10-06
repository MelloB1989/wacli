package wa

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	waLog "go.mau.fi/whatsmeow/util/log"
)

func pcmOf(v int16) []byte {
	b := make([]byte, frameBytes)
	for i := 0; i < len(b); i += 2 {
		binary.LittleEndian.PutUint16(b[i:], uint16(v))
	}
	return b
}

// readWav checks the header against the file and returns the sample data.
func readWav(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) < 44 || string(b[0:4]) != "RIFF" || string(b[8:16]) != "WAVEfmt " || string(b[36:40]) != "data" {
		t.Fatalf("%s: bad header", path)
	}
	data := b[44:]
	if got := binary.LittleEndian.Uint32(b[40:]); int(got) != len(data) {
		t.Fatalf("%s: data size %d, file holds %d", path, got, len(data))
	}
	if got := binary.LittleEndian.Uint32(b[4:]); int(got) != len(b)-8 {
		t.Fatalf("%s: riff size %d, want %d", path, got, len(b)-8)
	}
	if binary.LittleEndian.Uint16(b[20:]) != 1 || binary.LittleEndian.Uint16(b[22:]) != 1 ||
		binary.LittleEndian.Uint32(b[24:]) != 16000 || binary.LittleEndian.Uint32(b[28:]) != 32000 ||
		binary.LittleEndian.Uint16(b[32:]) != 2 || binary.LittleEndian.Uint16(b[34:]) != 16 {
		t.Fatalf("%s: wrong format fields", path)
	}
	return data
}

func firstDir(t *testing.T, r *callRecorder) string {
	t.Helper()
	d := r.Dir()
	if d == "" {
		t.Fatal("no recording dir")
	}
	return d
}

func TestRecorderWavHeaderAndAlignment(t *testing.T) {
	root := t.TempDir()
	t0 := time.Now()
	r := newCallRecorder(root, "CALL1", t0)
	r.Caller(pcmOf(100), t0)
	r.Caller(pcmOf(100), t0.Add(60*time.Millisecond))
	// A 2 s hole in the inbound stream must come out as silence, keeping the tracks on one clock.
	r.Caller(pcmOf(100), t0.Add(2*time.Second))
	r.Karmax(make([]float32, frameBytes/2), t0.Add(1*time.Second))
	r.Close("test")

	dir := firstDir(t, r)
	if !strings.Contains(dir, t0.Format("2006-01-02")) || !strings.HasSuffix(dir, "_CALL1") {
		t.Fatalf("dir = %s", dir)
	}
	caller := readWav(t, filepath.Join(dir, "caller.wav"))
	wantSamples := 2*16000 + 960
	if len(caller)/2 < wantSamples-8 || len(caller)/2 > wantSamples+8 {
		t.Fatalf("caller samples = %d, want ~%d", len(caller)/2, wantSamples)
	}
	// Frame 3 starts at 2 s and holds the signal; the hole before it is zero.
	at := func(sec float64) int16 { return int16(binary.LittleEndian.Uint16(caller[int(sec*16000)*2:])) }
	if at(0.01) != 100 || at(1.0) != 0 || at(2.01) != 100 {
		t.Fatalf("alignment wrong: %d %d %d", at(0.01), at(1.0), at(2.01))
	}
	karmax := readWav(t, filepath.Join(dir, "karmax.wav"))
	if n := len(karmax) / 2; n < 16000+960-8 || n > 16000+960+8 {
		t.Fatalf("karmax samples = %d, want lead-in silence plus one frame", n)
	}
}

func TestRecorderWavValidMidCall(t *testing.T) {
	r := newCallRecorder(t.TempDir(), "MID", time.Now())
	defer r.Close("test")
	r.Caller(pcmOf(5), time.Now())
	deadline := time.Now().Add(3 * time.Second)
	for {
		if d := r.Dir(); d != "" {
			if b, err := os.ReadFile(filepath.Join(d, "caller.wav")); err == nil && len(b) > 44 &&
				int(binary.LittleEndian.Uint32(b[40:])) == len(b)-44 {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("header never caught up with the data while the call was live")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestRecorderEventsAndMeta(t *testing.T) {
	r := newCallRecorder(t.TempDir(), "EV", time.Now())
	r.Event("start", "direction", "incoming", "group", true)
	r.Event("heard", "text", "hello", "language", "en")
	r.Note("peer", "x@lid")
	r.Close("peer hung up")
	dir := firstDir(t, r)

	f, err := os.Open(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var kinds []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("bad line %q: %v", sc.Text(), err)
		}
		if _, err := time.Parse(time.RFC3339Nano, m["ts"].(string)); err != nil {
			t.Fatalf("bad ts: %v", err)
		}
		kinds = append(kinds, m["kind"].(string))
	}
	if strings.Join(kinds, ",") != "start,heard" {
		t.Fatalf("kinds = %v", kinds)
	}
	var meta map[string]any
	b, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil || json.Unmarshal(b, &meta) != nil {
		t.Fatalf("meta: %v", err)
	}
	if meta["call_id"] != "EV" || meta["outcome"] != "peer hung up" || meta["peer"] != "x@lid" || meta["events"].(float64) != 2 {
		t.Fatalf("meta = %v", meta)
	}
}

// A writer that has not started must never stall the audio path.
func TestRecorderOverflowDropsInsteadOfBlocking(t *testing.T) {
	r := newCallRecorder(t.TempDir(), "", time.Now())
	done := make(chan struct{})
	go func() {
		for i := 0; i < recQueueLen*2; i++ {
			r.Caller(pcmOf(1), time.Now())
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("producer blocked on a full recorder")
	}
	if r.dropped.Load() == 0 {
		t.Fatal("overflow was not counted")
	}
	r.Close("test")
}

func TestPruneCallRecordings(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	for _, d := range []string{"2026-09-01", "2026-09-21", "2026-09-22", "2026-10-06"} {
		if err := os.MkdirAll(filepath.Join(root, d, "120000_X"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.MkdirAll(filepath.Join(root, "notes"), 0o700)
	if n := pruneCallRecordings(root, 14, now); n != 2 {
		t.Fatalf("removed %d, want 2", n)
	}
	for d, want := range map[string]bool{"2026-09-01": false, "2026-09-21": false, "2026-09-22": true, "2026-10-06": true, "notes": true} {
		_, err := os.Stat(filepath.Join(root, d))
		if (err == nil) != want {
			t.Fatalf("%s exists=%v want %v", d, err == nil, want)
		}
	}
}

func TestCallRecordEnv(t *testing.T) {
	t.Setenv("WACLI_CALL_RECORD", "off")
	if callRecordRoot() != "" {
		t.Fatal("off must disable recording")
	}
	t.Setenv("WACLI_CALL_RECORD", "")
	t.Setenv("WACLI_CALL_RECORD_DIR", "/x/calls")
	if callRecordRoot() != "/x/calls" {
		t.Fatal("dir override ignored")
	}
	t.Setenv("WACLI_CALL_RECORD_DAYS", "3")
	if callRecordDays() != 3 {
		t.Fatal("days override ignored")
	}
}

// A hangup that ends the call fires the call's end hook, which finishes the session again.
func TestFinishSurvivesHangupReenteringIt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		for {
			if _, _, err := c.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	conn, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, cancel := context.WithCancel(context.Background())
	v := &voiceSession{
		svc: &Service{log: waLog.Noop, queue: &callQueue{}}, sink: newStreamSink(), src: newStreamSource(),
		conn: conn, callID: "test", sttReady: make(chan struct{}), cancel: cancel,
	}
	v.rec = newCallRecorder(t.TempDir(), "RE", time.Now())
	hung := false
	v.hangup = func() error { hung = true; v.finish("call ended"); return nil }
	done := make(chan struct{})
	go func() { v.finish("brain hung up"); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		buf := make([]byte, 1<<16)
		t.Fatalf("finish deadlocked on its own hangup\n%s", buf[:runtime.Stack(buf, true)])
	}
	if !hung {
		t.Fatal("hangup was never sent")
	}
	if b, _ := os.ReadFile(filepath.Join(v.rec.Dir(), "meta.json")); !strings.Contains(string(b), "brain hung up") {
		t.Fatalf("meta = %s", b)
	}
}

func TestStreamTapsSeeRealFramesOnly(t *testing.T) {
	src := newStreamSource()
	var played int
	src.tap = func([]float32, time.Time) { played++ }
	if _, err := src.ReadFrame(); err != nil || played != 0 {
		t.Fatalf("silence was tapped: %d", played)
	}
	src.Push(pcmOf(7))
	src.Push(pcmOf(7))
	src.Push(pcmOf(7))
	if _, err := src.ReadFrame(); err != nil || played != 1 {
		t.Fatalf("played = %d, want 1", played)
	}
	sink := newStreamSink()
	var got []byte
	sink.tap = func(p []byte, _ time.Time) { got = p }
	_ = sink.WriteFrame(make([]float32, frameBytes/2))
	if len(got) != frameBytes {
		t.Fatalf("sink tap got %d bytes", len(got))
	}
}
