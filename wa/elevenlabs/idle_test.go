//go:build live

package elevenlabs

import (
	"context"
	"os"
	"testing"
	"time"
)

// An idle dialogue socket must outlive the server's 20 s limit.
func TestLiveIdleSocketSurvives(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	tts, err := Dial(ctx, Config{APIKey: os.Getenv("ELEVENLABS_API_KEY"), VoiceID: os.Getenv("ELEVENLABS_VOICE_ID"), Model: "eleven_v4_turbo"})
	if err != nil {
		t.Fatal(err)
	}
	defer tts.Close()
	select {
	case _, ok := <-tts.Audio():
		t.Fatalf("socket closed after idle (open=%v): %q", ok, tts.Err())
	case <-time.After(45 * time.Second):
	}
	if err := tts.Speak(ctx, "Still here."); err != nil {
		t.Fatal(err)
	}
	_ = tts.Flush(ctx)
	select {
	case c := <-tts.Audio():
		t.Logf("audio after idle: %d bytes", len(c))
	case <-time.After(8 * time.Second):
		t.Fatal("no audio after idle")
	}
}
