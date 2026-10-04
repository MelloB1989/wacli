package wa

import (
	"encoding/json"
	"strings"
	"testing"

	waLog "go.mau.fi/whatsmeow/util/log"
)

func TestOfferKeepsOnlyTheNewestUtterance(t *testing.T) {
	// Observed live before this existed: "Hi", "Hi", then a question — the
	// reply to the first arrived after the second was spoken, and the question
	// went unanswered. A queue is what made the conversation run a turn behind;
	// a caller who keeps talking wants an answer to their latest thought.
	v := &voiceSession{svc: &Service{log: waLog.Noop}, turns: make(chan string, 1)}
	v.offer("Hi")
	v.offer("Hi again")
	v.offer("what are my pending tasks?")

	if got := <-v.turns; got != "what are my pending tasks?" {
		t.Errorf("runner should get the newest utterance, got %q", got)
	}
	select {
	case extra := <-v.turns:
		t.Errorf("nothing stale should remain, found %q", extra)
	default:
	}
}

func TestOfferNeverBlocks(t *testing.T) {
	// The transcription goroutine calls this; blocking it stalls the call.
	v := &voiceSession{svc: &Service{log: waLog.Noop}, turns: make(chan string, 1)}
	for i := 0; i < 50; i++ {
		v.offer("utterance")
	}
}

func TestStartMsgCarriesDirectionAndBrief(t *testing.T) {
	v := &voiceSession{
		opts:   VoiceBrainOptions{Language: "en-IN", Brief: "confirm Friday's meeting"},
		callID: "c1", peer: "p@s.whatsapp.net", peerName: "Sam",
	}
	m := v.startMsg("outgoing")
	if m.Type != "start" || m.Direction != "outgoing" || m.Brief != "confirm Friday's meeting" {
		t.Errorf("unexpected start message: %+v", m)
	}
	b, _ := json.Marshal(v.startMsg("incoming"))
	v.opts.Brief = ""
	b2, _ := json.Marshal(v.startMsg("incoming"))
	if !strings.Contains(string(b), `"brief"`) || strings.Contains(string(b2), "brief") {
		t.Errorf("brief should be sent only when set: %s / %s", b, b2)
	}
}

func TestValidateBrainCall(t *testing.T) {
	if validateBrainCall(true, "hi", "") == nil || validateBrainCall(true, "", "a.wav") == nil {
		t.Error("brain with say/audio must be rejected")
	}
	if validateBrainCall(true, "", "") != nil || validateBrainCall(false, "hi", "a.wav") != nil {
		t.Error("valid combinations rejected")
	}
}

func TestAnsweringACallDisarmsItsRingOut(t *testing.T) {
	r := newCallRegistry()
	r.put(&CallInfo{CallID: "c1", State: CallStateRinging, Direction: CallDirectionOut})
	fired := false
	r.armRingTimeout("c1", func() { fired = true })
	r.setState("c1", CallStateAccepted)
	if !fired {
		t.Fatal("answering left the ring-out armed; it would hang up mid-call")
	}
}
