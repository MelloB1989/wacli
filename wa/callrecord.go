package wa

import (
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Per-call recording for debugging: both audio tracks, an event log and a summary.
//
// Nothing on the audio path waits on disk. Producers hand items to a buffered
// channel; one writer goroutine owns every file. A full channel drops the item and counts it.

const (
	recSampleRate = 16000
	recQueueLen   = 4096
	// recFlushEvery is how often WAV headers are rewritten, so a killed process leaves playable files.
	recFlushEvery = 500 * time.Millisecond
	// recGapSlack is the timing wobble tolerated before silence is inserted: one frame.
	recGapSlack = frameBytes / 2
	// recMaxPad bounds one silence fill so a clock jump cannot write gigabytes.
	recMaxPad = 10 * 60 * recSampleRate * 2

	defaultCallRecordDays = 14
)

type recItem struct {
	kind   byte // 'c' caller pcm, 'k' karmax pcm, 'e' event, 'q' quit
	at     time.Time
	pcm    []byte
	frame  []float32
	fields map[string]any
}

// wavTrack is one mono s16le file kept aligned to the call's wall clock.
type wavTrack struct {
	f     *os.File
	t0    time.Time
	bytes int64
}

func openWav(path string, t0 time.Time) (*wavTrack, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	w := &wavTrack{f: f, t0: t0}
	if err := w.header(); err != nil {
		_ = f.Close()
		return nil, err
	}
	return w, nil
}

func (w *wavTrack) header() error {
	var h [44]byte
	copy(h[0:], "RIFF")
	binary.LittleEndian.PutUint32(h[4:], uint32(36+w.bytes))
	copy(h[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(h[16:], 16)
	binary.LittleEndian.PutUint16(h[20:], 1)
	binary.LittleEndian.PutUint16(h[22:], 1)
	binary.LittleEndian.PutUint32(h[24:], recSampleRate)
	binary.LittleEndian.PutUint32(h[28:], recSampleRate*2)
	binary.LittleEndian.PutUint16(h[32:], 2)
	binary.LittleEndian.PutUint16(h[34:], 16)
	copy(h[36:], "data")
	binary.LittleEndian.PutUint32(h[40:], uint32(w.bytes))
	_, err := w.f.WriteAt(h[:], 0)
	return err
}

// write appends pcm that began at `at`, first filling any gap since the last write with silence.
func (w *wavTrack) write(pcm []byte, at time.Time) {
	want := int64(at.Sub(w.t0).Seconds()*recSampleRate) * 2
	if gap := want - w.bytes; gap > recGapSlack {
		if gap > recMaxPad {
			gap = recMaxPad
		}
		gap &^= 1
		if _, err := w.f.WriteAt(make([]byte, gap), 44+w.bytes); err == nil {
			w.bytes += gap
		}
	}
	if n, err := w.f.WriteAt(pcm, 44+w.bytes); err == nil {
		w.bytes += int64(n)
	}
}

func (w *wavTrack) close() {
	_ = w.header()
	_ = w.f.Close()
}

// callRecorder records one call. The zero value is unusable; a nil *callRecorder is a no-op.
type callRecorder struct {
	root string
	t0   time.Time
	ch   chan recItem
	done chan struct{}

	begun   chan struct{}
	beginMu sync.Once
	closeMu sync.Once
	closed  atomic.Bool

	mu      sync.Mutex
	callID  string
	meta    map[string]any
	dir     string
	dropped atomic.Int64
	callerB atomic.Int64
	karmaxB atomic.Int64
	eventsN atomic.Int64
	outcome string
}

// callRecordRoot is where recordings go, or "" when recording is off.
func callRecordRoot() string {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("WACLI_CALL_RECORD")), "off") {
		return ""
	}
	if d := strings.TrimSpace(os.Getenv("WACLI_CALL_RECORD_DIR")); d != "" {
		return d
	}
	return filepath.Join(DataDir, "calls")
}

// callRecordDays is the retention window.
func callRecordDays() int {
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("WACLI_CALL_RECORD_DAYS"))); err == nil && n > 0 {
		return n
	}
	return defaultCallRecordDays
}

// newCallRecorder starts a recorder under root; callID may be empty until SetCallID.
func newCallRecorder(root, callID string, now time.Time) *callRecorder {
	if root == "" {
		return nil
	}
	r := &callRecorder{
		root: root, t0: now, callID: callID,
		ch: make(chan recItem, recQueueLen), done: make(chan struct{}),
		begun: make(chan struct{}),
	}
	if callID != "" {
		r.beginMu.Do(func() { close(r.begun) })
	}
	go r.run()
	return r
}

// SetCallID names the call once it is known; outgoing calls learn it after the offer.
func (r *callRecorder) SetCallID(id string) {
	if r == nil || id == "" {
		return
	}
	r.mu.Lock()
	if r.callID == "" {
		r.callID = id
	}
	r.mu.Unlock()
	r.beginMu.Do(func() { close(r.begun) })
}

// Dir is the recording directory, once it exists.
func (r *callRecorder) Dir() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dir
}

func (r *callRecorder) put(it recItem) {
	if r.closed.Load() {
		return
	}
	select {
	case r.ch <- it:
	default:
		r.dropped.Add(1)
	}
}

// Caller records inbound pcm exactly as it is fed to transcription.
func (r *callRecorder) Caller(pcm []byte, at time.Time) {
	if r == nil {
		return
	}
	r.put(recItem{kind: 'c', at: at, pcm: pcm})
}

// Karmax records one frame as it is played into the call.
func (r *callRecorder) Karmax(frame []float32, at time.Time) {
	if r == nil {
		return
	}
	r.put(recItem{kind: 'k', at: at, frame: frame})
}

// Event logs one line of events.jsonl.
func (r *callRecorder) Event(kind string, kv ...any) {
	if r == nil {
		return
	}
	f := map[string]any{"kind": kind}
	for i := 0; i+1 < len(kv); i += 2 {
		if k, ok := kv[i].(string); ok {
			f[k] = kv[i+1]
		}
	}
	r.put(recItem{kind: 'e', at: time.Now(), fields: f})
}

// Note stores a field for meta.json.
func (r *callRecorder) Note(key string, val any) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.meta == nil {
		r.meta = map[string]any{}
	}
	r.meta[key] = val
	r.mu.Unlock()
}

// Close flushes everything and writes meta.json; safe to call repeatedly.
func (r *callRecorder) Close(outcome string) {
	if r == nil {
		return
	}
	r.closeMu.Do(func() {
		r.mu.Lock()
		r.outcome = outcome
		r.mu.Unlock()
		// A call that never got an id (offer failed) still gets a directory.
		r.SetCallID("unplaced")
		r.closed.Store(true)
		r.ch <- recItem{kind: 'q', at: time.Now()}
		<-r.done
	})
}

func (r *callRecorder) run() {
	defer close(r.done)
	<-r.begun
	r.mu.Lock()
	id := r.callID
	r.mu.Unlock()
	dir := filepath.Join(r.root, r.t0.Format("2006-01-02"), r.t0.Format("150405")+"_"+id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		for it := range r.ch {
			if it.kind == 'q' {
				return
			}
		}
		return
	}
	r.mu.Lock()
	r.dir = dir
	r.mu.Unlock()
	caller, _ := openWav(filepath.Join(dir, "caller.wav"), r.t0)
	karmax, _ := openWav(filepath.Join(dir, "karmax.wav"), r.t0)
	events, _ := os.OpenFile(filepath.Join(dir, "events.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	defer func() {
		if caller != nil {
			caller.close()
		}
		if karmax != nil {
			karmax.close()
		}
		if events != nil {
			_ = events.Close()
		}
	}()
	flush := time.NewTicker(recFlushEvery)
	defer flush.Stop()
	writeEvent := func(at time.Time, f map[string]any) {
		if events == nil {
			return
		}
		f["ts"] = at.Format(time.RFC3339Nano)
		if b, err := json.Marshal(f); err == nil {
			_, _ = events.Write(append(b, '\n'))
			r.eventsN.Add(1)
		}
	}
	for {
		select {
		case <-flush.C:
			if caller != nil {
				_ = caller.header()
			}
			if karmax != nil {
				_ = karmax.header()
			}
		case it := <-r.ch:
			switch it.kind {
			case 'c':
				if caller != nil {
					caller.write(it.pcm, it.at)
					r.callerB.Store(caller.bytes)
				}
			case 'k':
				if karmax != nil {
					karmax.write(floatToPCM(it.frame), it.at)
					r.karmaxB.Store(karmax.bytes)
				}
			case 'e':
				writeEvent(it.at, it.fields)
			case 'q':
				if d := r.dropped.Load(); d > 0 {
					writeEvent(time.Now(), map[string]any{"kind": "recorder_dropped", "items": d})
				}
				r.writeMeta(dir, id, time.Now())
				return
			}
		}
	}
}

func (r *callRecorder) writeMeta(dir, id string, end time.Time) {
	r.mu.Lock()
	m := map[string]any{}
	for k, v := range r.meta {
		m[k] = v
	}
	outcome := r.outcome
	r.mu.Unlock()
	m["call_id"] = id
	m["started_at"] = r.t0.Format(time.RFC3339Nano)
	m["ended_at"] = end.Format(time.RFC3339Nano)
	m["duration_s"] = end.Sub(r.t0).Seconds()
	m["outcome"] = outcome
	m["events"] = r.eventsN.Load()
	m["caller_seconds"] = float64(r.callerB.Load()) / (recSampleRate * 2)
	m["karmax_seconds"] = float64(r.karmaxB.Load()) / (recSampleRate * 2)
	m["recorder_dropped"] = r.dropped.Load()
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, "meta.json"), b, 0o600)
}

// pruneCallRecordings removes day directories older than days. Returns how many were removed.
func pruneCallRecordings(root string, days int, now time.Time) int {
	if root == "" || days <= 0 {
		return 0
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0
	}
	cutoff := now.AddDate(0, 0, -days).Format("2006-01-02")
	removed := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := time.Parse("2006-01-02", e.Name()); err != nil {
			continue
		}
		if e.Name() < cutoff {
			if os.RemoveAll(filepath.Join(root, e.Name())) == nil {
				removed++
			}
		}
	}
	return removed
}

var recordJanitor sync.Once

// startCallRecordJanitor prunes at startup and daily.
func startCallRecordJanitor(logf func(string, ...any)) {
	recordJanitor.Do(func() {
		root := callRecordRoot()
		if root == "" {
			return
		}
		go func() {
			for {
				if n := pruneCallRecordings(root, callRecordDays(), time.Now()); n > 0 && logf != nil {
					logf("pruned %d day(s) of call recordings older than %d days", n, callRecordDays())
				}
				time.Sleep(24 * time.Hour)
			}
		}()
	})
}
