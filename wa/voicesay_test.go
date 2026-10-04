package wa

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	waLog "go.mau.fi/whatsmeow/util/log"

	"github.com/MelloB1989/wacli/wa/speech"
)

// opTTS records the order of Speak and Flush calls.
type opTTS struct {
	mu    sync.Mutex
	ops   []string
	audio chan []byte
}

func newOpTTS() *opTTS { return &opTTS{audio: make(chan []byte, 8)} }

func (f *opTTS) Speak(_ context.Context, text string) error {
	f.mu.Lock()
	f.ops = append(f.ops, "speak:"+text)
	f.mu.Unlock()
	return nil
}
func (f *opTTS) Flush(context.Context) error {
	f.mu.Lock()
	f.ops = append(f.ops, "flush")
	f.mu.Unlock()
	return nil
}
func (f *opTTS) Audio() <-chan []byte { return f.audio }
func (f *opTTS) Err() string          { return "" }
func (f *opTTS) Close() error         { return nil }
func (f *opTTS) got() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ops...)
}

func newSayTestSession(tts *opTTS) *voiceSession {
	v := &voiceSession{svc: &Service{log: waLog.Noop}, src: newStreamSource(), tts: tts, callID: "t"}
	v.latest.Store(7)
	return v
}

// The first sentence is generated at once; the rest join the same stream and
// one flush closes the turn.
func TestStreamedSaysShareOneStreamAndFlushOnce(t *testing.T) {
	tts := newOpTTS()
	v := newSayTestSession(tts)
	ctx := context.Background()
	v.handleSay(ctx, brainMsg{Type: "say", Text: "First.", For: 7})
	v.handleSay(ctx, brainMsg{Type: "say", Text: "Second.", For: 7, More: true})
	v.handleSay(ctx, brainMsg{Type: "say", Text: "Third.", For: 7, More: true})
	v.flushNow(ctx)
	want := []string{"speak:First.", "flush", "speak:Second.", "speak:Third.", "flush"}
	if got := tts.got(); !reflect.DeepEqual(got, want) {
		t.Fatalf("ops = %v, want %v", got, want)
	}
}

// A closing flush that never arrives must not strand the tail of a reply.
func TestQueuedTextIsFlushedWhenTheReplyStalls(t *testing.T) {
	tts := newOpTTS()
	v := newSayTestSession(tts)
	v.handleSay(context.Background(), brainMsg{Type: "say", Text: "Tail.", For: 7, More: true})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := tts.got(); len(got) == 2 && got[1] == "flush" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("never flushed: %v", tts.got())
}

// After a barge-in the sentences still in flight for that reply are not spoken,
// but the next utterance's reply is.
func TestBargeInDropsTheRestOfTheStreamedReply(t *testing.T) {
	tts := newOpTTS()
	fresh := newOpTTS()
	orig := ttsDialer
	ttsDialer = func(context.Context, string, string) (speech.TTS, string, error) { return fresh, providerSarvam, nil }
	t.Cleanup(func() { ttsDialer = orig })

	v := newSayTestSession(tts)
	ctx := context.Background()
	v.handleSay(ctx, brainMsg{Type: "say", Text: "One.", For: 7})
	v.interrupt()
	deadline := time.Now().Add(2 * time.Second)
	for v.currentTTS() != speech.TTS(fresh) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	v.handleSay(ctx, brainMsg{Type: "say", Text: "Two.", For: 7, More: true})
	v.flushNow(ctx)
	if got := fresh.got(); len(got) > 1 {
		t.Fatalf("the interrupted reply kept speaking: %v", got)
	}
	v.latest.Store(8)
	v.handleSay(ctx, brainMsg{Type: "say", Text: "New.", For: 8})
	if got := fresh.got(); len(got) < 2 || got[len(got)-2] != "speak:New." {
		t.Fatalf("the next reply was not spoken: %v", got)
	}
}

type tagTTS struct{ *opTTS }

func (tagTTS) SupportsTags() bool { return true }

func TestTagsAreStrippedUnlessTheVoicePerformsThem(t *testing.T) {
	plain := newOpTTS()
	v := newSayTestSession(plain)
	v.handleSay(context.Background(), brainMsg{Type: "say", Text: "[laughs] That is funny.", For: 7})
	if got := plain.got(); len(got) == 0 || got[0] != "speak:That is funny." {
		t.Fatalf("plain voice got %v", got)
	}
	inner := newOpTTS()
	v2 := newSayTestSession(inner)
	v2.tts = tagTTS{inner}
	v2.handleSay(context.Background(), brainMsg{Type: "say", Text: "[laughs] That is funny.", For: 7})
	if got := inner.got(); len(got) == 0 || got[0] != "speak:[laughs] That is funny." {
		t.Fatalf("tag voice got %v", got)
	}
	if m := v2.startMsg("incoming"); !m.TTSTags {
		t.Fatal("start did not advertise tags")
	}
	if m := v.startMsg("incoming"); m.TTSTags {
		t.Fatal("plain voice advertised tags")
	}
}
