//go:build live

package elevenlabs

import (
	"context"
	"os"
	"testing"
	"time"
)

var liveSentences = []string{
	"Sure, I can help you with that today.",
	"First, let me check the details of your booking carefully.",
	"Then I will confirm the timing with you and make sure everything lines up.",
}

// TestLiveSentencePattern drives wacli's turn pattern and reports PCM delivered.
func TestLiveSentencePattern(t *testing.T) {
	key, voice := os.Getenv("ELEVENLABS_API_KEY"), os.Getenv("ELEVENLABS_VOICE_ID")
	if key == "" || voice == "" {
		t.Skip("no ElevenLabs env")
	}
	for _, model := range []string{"eleven_v4_turbo", "eleven_flash_v2_5"} {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		tts, err := Dial(ctx, Config{APIKey: key, VoiceID: voice, Model: model})
		if err != nil {
			t.Fatal(err)
		}
		total := 0
		done := make(chan struct{})
		go func() {
			defer close(done)
			for c := range tts.Audio() {
				total += len(c)
			}
		}()
		_ = tts.Speak(ctx, liveSentences[0])
		_ = tts.Flush(ctx)
		for _, s := range liveSentences[1:] {
			time.Sleep(100 * time.Millisecond)
			_ = tts.Speak(ctx, s)
		}
		time.Sleep(400 * time.Millisecond)
		_ = tts.Flush(ctx)
		select {
		case <-done:
		case <-time.After(8 * time.Second):
		}
		t.Logf("%s: %d bytes = %.2fs audio, err=%q", model, total, float64(total)/32000, tts.Err())
		tts.Close()
		cancel()
	}
}
