package wa

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	waLog "go.mau.fi/whatsmeow/util/log"

	"github.com/MelloB1989/wacli/wa/speech"
)

// fakeTTS is a synthesiser that either refuses whatever it is given — the way
// ElevenLabs refuses a library voice on the free tier, after accepting the
// text — or plays it back as audio.
type fakeTTS struct {
	refuse string
	audio  chan []byte

	mu    sync.Mutex
	said  []string
	err   string
	close sync.Once
}

func newFakeTTS(refuse string) *fakeTTS {
	return &fakeTTS{refuse: refuse, audio: make(chan []byte, 16)}
}

func (f *fakeTTS) Speak(_ context.Context, text string) error {
	f.mu.Lock()
	f.said = append(f.said, text)
	f.mu.Unlock()
	return nil
}

func (f *fakeTTS) Flush(context.Context) error {
	if f.refuse != "" {
		f.mu.Lock()
		f.err = f.refuse
		f.mu.Unlock()
		f.close.Do(func() { close(f.audio) })
		return nil
	}
	f.audio <- make([]byte, 1920)
	return nil
}

func (f *fakeTTS) Audio() <-chan []byte { return f.audio }
func (f *fakeTTS) Err() string          { f.mu.Lock(); defer f.mu.Unlock(); return f.err }
func (f *fakeTTS) Close() error         { f.close.Do(func() { close(f.audio) }); return nil }
func (f *fakeTTS) spoken() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.said...)
}

func TestRefusedGreetingIsSpokenByTheFallback(t *testing.T) {
	refusedMu.Lock()
	refusedUntil = map[string]time.Time{}
	refusedMu.Unlock()

	primary := newFakeTTS("payment_required Free users cannot use library voices via the API.")
	fallback := newFakeTTS("")
	orig := ttsDialer
	ttsDialer = func(context.Context, string, string) (speech.TTS, string, error) {
		return fallback, providerSarvam, nil
	}
	t.Cleanup(func() { ttsDialer = orig })

	v := &voiceSession{
		svc: &Service{log: waLog.Noop}, src: newStreamSource(),
		tts: primary, ttsProvider: providerElevenLabs, callID: "test",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go v.pumpVoice(ctx)

	if err := v.speak(ctx, "Hi, this is KARMAX.", true); err != nil {
		t.Fatalf("speak: %v", err)
	}

	deadline := time.After(2 * time.Second)
	for {
		if got := fallback.spoken(); len(got) == 1 && got[0] == "Hi, this is KARMAX." {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("the fallback said %v; the refused greeting was lost", fallback.spoken())
		case <-time.After(10 * time.Millisecond):
		}
	}
	if v.currentTTSProvider() != providerSarvam {
		t.Errorf("provider = %q, want the fallback", v.currentTTSProvider())
	}
	if !refused(providerElevenLabs) {
		t.Error("the refusing provider should be skipped for the next call")
	}
}

// A barge-in discards the rest of a reply; switching provider must not bring
// the discarded sentence back.
func TestNothingIsRespokenAfterABargeIn(t *testing.T) {
	fallback := newFakeTTS("")
	orig := ttsDialer
	ttsDialer = func(context.Context, string, string) (speech.TTS, string, error) {
		return fallback, providerSarvam, nil
	}
	t.Cleanup(func() { ttsDialer = orig })

	v := &voiceSession{svc: &Service{log: waLog.Noop}, src: newStreamSource(), callID: "test"}
	v.addPending("the rest of a reply the caller talked over", true)
	// interrupt swaps the synthesiser in the background; wait for it, both to
	// test the state after the swap and so the dialer is not restored under it.
	v.interrupt()
	deadline := time.Now().Add(2 * time.Second)
	for v.currentTTS() != speech.TTS(fallback) {
		if time.Now().After(deadline) {
			t.Fatal("the synthesiser was never replaced after the barge-in")
		}
		time.Sleep(5 * time.Millisecond)
	}
	v.respeakPending(context.Background())
	if got := fallback.spoken(); len(got) != 0 {
		t.Fatalf("after a barge-in the fallback said %v", got)
	}
}

// Audio arriving means the text was accepted; it must not be said twice.
func TestPlayedTextIsNotRespoken(t *testing.T) {
	v := &voiceSession{svc: &Service{log: waLog.Noop}}
	v.addPending("already playing", true)
	v.markAudio()
	if lines, _ := v.takePending(); len(lines) != 0 {
		t.Fatalf("pending after audio = %v", lines)
	}
}

// ctxBoundTTS behaves like the real providers in the one way that mattered:
// its audio stream ends when the context it was dialled with is cancelled.
func ctxBoundTTS(ctx context.Context) *fakeTTS {
	f := newFakeTTS("")
	go func() {
		<-ctx.Done()
		f.close.Do(func() { close(f.audio) })
	}()
	return f
}

// The live call on 29 Sep: ElevenLabs refused the greeting, the session
// switched to Sarvam, and the Sarvam socket died half a second later — because
// it had been dialled under a timeout that was cancelled as the dial returned.
// Three redials, three instant deaths, and the call had no voice.
func TestAReplacementOutlivesItsDial(t *testing.T) {
	var fallback *fakeTTS
	orig := ttsDialer
	ttsDialer = func(ctx context.Context, _, _ string) (speech.TTS, string, error) {
		fallback = ctxBoundTTS(ctx)
		return fallback, providerSarvam, nil
	}
	t.Cleanup(func() { ttsDialer = orig })

	sess, cancel := context.WithCancel(context.Background())
	defer cancel()
	v := &voiceSession{svc: &Service{log: waLog.Noop}, src: newStreamSource(), callID: "test", ctx: sess}
	v.replaceTTS()

	select {
	case _, open := <-fallback.Audio():
		if !open {
			t.Fatal("the replacement synthesiser died as soon as it was dialled")
		}
	case <-time.After(200 * time.Millisecond):
		// Still open: it lives as long as the call, as it should.
	}
	if err := v.speak(sess, "still here", true); err != nil {
		t.Fatalf("speak on the replacement: %v", err)
	}
}

// fakeSTT records what reached transcription.
type fakeSTT struct {
	mu     sync.Mutex
	frames int
	events chan speech.Event
}

func (f *fakeSTT) Send(context.Context, []byte) error {
	f.mu.Lock()
	f.frames++
	f.mu.Unlock()
	return nil
}
func (f *fakeSTT) Events() <-chan speech.Event { return f.events }
func (f *fakeSTT) Close() error                { return nil }
func (f *fakeSTT) got() int                    { f.mu.Lock(); defer f.mu.Unlock(); return f.frames }

// Modulate's first connection after a quiet spell took six seconds, and the
// call waited for it before answering. Now the call answers first — so audio
// the caller sends before transcription is up has to be held, not lost.
func TestAudioBeforeTranscriptionConnectsIsHeld(t *testing.T) {
	v := &voiceSession{svc: &Service{log: waLog.Noop}, sink: newStreamSink(), callID: "test", sttReady: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go v.pumpMic(ctx)

	frame := make([]float32, 960)
	for i := 0; i < 5; i++ {
		if err := v.sink.WriteFrame(frame); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(50 * time.Millisecond)

	stt := &fakeSTT{events: make(chan speech.Event)}
	v.sttMu.Lock()
	v.stt = stt
	v.sttMu.Unlock()
	close(v.sttReady)

	// The next frame releases the held ones ahead of itself.
	if err := v.sink.WriteFrame(frame); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for stt.got() < 6 {
		if time.Now().After(deadline) {
			t.Fatalf("transcription received %d frames, want all 6: audio from before it connected was lost", stt.got())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A session whose transcription never connects must still shut down cleanly.
func TestFinishWithoutTranscription(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		_, _, _ = c.Read(r.Context())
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
	v.finish("test")
}
