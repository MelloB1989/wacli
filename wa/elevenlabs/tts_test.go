package elevenlabs

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func audioMsg(b []byte) []byte {
	return []byte(`{"audio":"` + base64.StdEncoding.EncodeToString(b) + `"}`)
}

// PCM split on an odd byte shifts every following sample by half a sample,
// which turns the rest of the reply into noise.
func TestOddChunksStaySampleAligned(t *testing.T) {
	tts := &TTS{}
	a, _, _ := tts.decode(audioMsg([]byte{1, 2, 3}))
	b, _, _ := tts.decode(audioMsg([]byte{4, 5, 6}))
	if len(a)%2 != 0 || len(b)%2 != 0 {
		t.Fatalf("chunks of %d and %d bytes are not whole samples", len(a), len(b))
	}
	got := append(a, b...)
	want := []byte{1, 2, 3, 4, 5, 6}
	if string(got) != string(want) {
		t.Fatalf("reassembled %v, want %v", got, want)
	}
}

func TestFinalIsReported(t *testing.T) {
	tts := &TTS{}
	if _, final, problem := tts.decode([]byte(`{"isFinal":true,"audio":null}`)); !final || problem != "" {
		t.Fatalf("final=%v problem=%q", final, problem)
	}
}

// The refusal that stopped Jean on the free tier arrives as a message, not an
// HTTP status, and has to surface as the reason rather than as silence.
func TestRefusalIsReported(t *testing.T) {
	tts := &TTS{}
	_, _, problem := tts.decode([]byte(`{"message":"Free users cannot use library voices via the API.","error":"payment_required","code":1008}`))
	if problem == "" {
		t.Fatal("a refusal decoded as nothing")
	}
}

func TestGarbageIsIgnored(t *testing.T) {
	tts := &TTS{}
	if pcm, final, problem := tts.decode([]byte(`nonsense`)); pcm != nil || final || problem != "" {
		t.Fatalf("garbage decoded as pcm=%v final=%v problem=%q", pcm, final, problem)
	}
}

func TestUsesDialogueByModelFamily(t *testing.T) {
	for m, want := range map[string]bool{
		"eleven_v4_turbo": true, "eleven_v3": true, "ELEVEN_V3_x": true,
		"eleven_flash_v2_5": false, "": false, "eleven_multilingual_v2": false,
	} {
		if UsesDialogue(m) != want {
			t.Errorf("UsesDialogue(%q) = %v", m, !want)
		}
	}
}

// The dialogue socket takes voices first, then inputs with flush, and ends on close_socket.
func TestDialogueSocketMessageShapes(t *testing.T) {
	var mu sync.Mutex
	var got []string
	var path, query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, query = r.URL.Path, r.URL.RawQuery
		if r.Header.Get("xi-api-key") != "k" {
			http.Error(w, "no key", 401)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			_, data, err := c.Read(context.Background())
			if err != nil {
				return
			}
			mu.Lock()
			got = append(got, string(data))
			mu.Unlock()
			if strings.Contains(string(data), `"flush":true`) {
				_ = c.Write(context.Background(), websocket.MessageText, audioMsg([]byte{1, 2, 3, 4}))
			}
			if strings.Contains(string(data), "close_socket") {
				_ = c.Write(context.Background(), websocket.MessageText, []byte(`{"audio":null,"is_final":true}`))
				return
			}
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	tts, err := Dial(ctx, Config{APIKey: "k", VoiceID: "v1", Model: "eleven_v4_turbo", BaseURL: "ws" + strings.TrimPrefix(srv.URL, "http")})
	if err != nil {
		t.Fatal(err)
	}
	if !tts.SupportsTags() {
		t.Error("a v4 model should support tags")
	}
	if err := tts.Speak(ctx, "[excited] Hello there."); err != nil {
		t.Fatal(err)
	}
	if err := tts.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case pcm := <-tts.Audio():
		if len(pcm) != 4 {
			t.Fatalf("pcm = %v", pcm)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no audio")
	}
	_ = tts.Close()
	deadline := time.After(2 * time.Second)
	for range tts.Audio() {
		select {
		case <-deadline:
			t.Fatal("audio never ended")
		default:
		}
	}

	if path != "/v1/text-to-dialogue/stream-input" || !strings.Contains(query, "model_id=eleven_v4_turbo") || !strings.Contains(query, "output_format=pcm_16000") {
		t.Fatalf("endpoint = %s?%s", path, query)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{
		`{"voices":["v1"]}`,
		`{"inputs":[{"text":"[excited] Hello there. ","voice_id":"v1"}]}`,
		`{"inputs":[{"text":" ","voice_id":"v1"}],"flush":true}`,
		`{"close_socket":true}`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("messages:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestFlashModelKeepsTheSpeechSocket(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		c, err := websocket.Accept(w, r, nil)
		if err == nil {
			c.CloseNow()
		}
	}))
	defer srv.Close()
	tts, err := Dial(context.Background(), Config{APIKey: "k", VoiceID: "v1", BaseURL: "ws" + strings.TrimPrefix(srv.URL, "http")})
	if err != nil {
		t.Fatal(err)
	}
	defer tts.Close()
	if path != "/v1/text-to-speech/v1/stream-input" || tts.SupportsTags() {
		t.Fatalf("path %q tags %v", path, tts.SupportsTags())
	}
}

// The dialogue socket closes after 20 s idle, so its keepalive must beat the speech socket's cadence.
func TestDialogueKeepaliveBeatsTheIdleLimit(t *testing.T) {
	old := dialogueKeepaliveEvery
	dialogueKeepaliveEvery = 100 * time.Millisecond
	t.Cleanup(func() { dialogueKeepaliveEvery = old })
	ka := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			_, data, err := c.Read(context.Background())
			if err != nil {
				return
			}
			if strings.Contains(string(data), "keep_alive") {
				select {
				case ka <- struct{}{}:
				default:
				}
			}
		}
	}))
	defer srv.Close()
	tts, err := Dial(context.Background(), Config{APIKey: "k", VoiceID: "v1", Model: "eleven_v4_turbo", BaseURL: "ws" + strings.TrimPrefix(srv.URL, "http")})
	if err != nil {
		t.Fatal(err)
	}
	defer tts.Close()
	select {
	case <-ka:
	case <-time.After(2 * time.Second):
		t.Fatal("no keep_alive on an idle dialogue socket")
	}
}
