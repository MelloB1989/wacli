//go:build live

package wa

import (
	"context"
	"testing"
	"time"

	waLog "go.mau.fi/whatsmeow/util/log"
)

// TestLiveReplyPlaysThrough pushes a three-sentence reply through the real
// session path and counts the frames the codec would have pulled.
func TestLiveReplyPlaysThrough(t *testing.T) {
	if !elevenLabsConfigured() {
		t.Skip("no ElevenLabs env")
	}
	for _, model := range []string{"eleven_v4_turbo", "eleven_flash_v2_5"} {
		t.Setenv("ELEVENLABS_MODEL", model)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		tts, prov, err := dialTTS(ctx, "en-IN", "")
		if err != nil || prov != providerElevenLabs {
			t.Fatalf("dial: %v %s", err, prov)
		}
		v := &voiceSession{svc: &Service{log: waLog.Noop}, src: newStreamSource(), tts: tts, callID: "t", ctx: ctx}
		v.latest.Store(7)
		go v.pumpVoice(ctx)
		stop := make(chan struct{})
		go func() {
			tick := time.NewTicker(60 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-stop:
					return
				case <-tick.C:
					_, _ = v.src.ReadFrame()
				}
			}
		}()
		start := time.Now()
		v.handleSay(ctx, brainMsg{Type: "say", Text: "Sure, I can help you with that today.", For: 7})
		v.handleSay(ctx, brainMsg{Type: "say", Text: "First, let me check the details of your booking carefully.", For: 7, More: true})
		v.handleSay(ctx, brainMsg{Type: "say", Text: "Then I will confirm the timing with you and make sure everything lines up.", For: 7, More: true})
		time.Sleep(14 * time.Second)
		close(stop)
		played, under, dropped := v.src.Stats()
		t.Logf("%s: played %d frames (%.2fs) underruns=%d dropped=%d depth=%d in %v", model, played, float64(played)*0.06, under, dropped, v.src.Depth(), time.Since(start).Round(time.Second))
		cancel()
		tts.Close()
	}
}
