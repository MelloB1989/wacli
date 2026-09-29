package wa

import (
	"context"
	"sync"
	"testing"
	"time"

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
