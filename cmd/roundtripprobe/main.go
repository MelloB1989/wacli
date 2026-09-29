// roundtripprobe speaks a line through ElevenLabs and hears it back through
// Modulate, at real-time pace — the whole speech path of a call with no phone
// in the middle. It reports time-to-first-audio, because that is the silence a
// caller sits through, and what the transcriber heard, because that is proof
// the audio is intact.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/MelloB1989/wacli/wa/elevenlabs"
	"github.com/MelloB1989/wacli/wa/modulate"
	"github.com/MelloB1989/wacli/wa/sarvam"
	"github.com/MelloB1989/wacli/wa/speech"
)

func main() {
	text := flag.String("text", "Hi, this is KARMAX. Kartik asked me to check on the report, and it went out yesterday.", "line to speak")
	out := flag.String("out", "", "also write the synthesised PCM here")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	t0 := time.Now()
	tts, err := elevenlabs.Dial(ctx, elevenlabs.Config{
		APIKey:  strings.TrimSpace(os.Getenv("ELEVENLABS_API_KEY")),
		VoiceID: strings.TrimSpace(os.Getenv("ELEVENLABS_VOICE_ID")),
	})
	if err != nil {
		fmt.Println("tts dial:", err)
		os.Exit(1)
	}
	fmt.Printf("tts connected in %v\n", time.Since(t0).Round(time.Millisecond))

	t1 := time.Now()
	for _, s := range sarvam.SplitSentences(*text) {
		if err := tts.Speak(ctx, s); err != nil {
			fmt.Println("speak:", err)
			os.Exit(1)
		}
	}
	if err := tts.Flush(ctx); err != nil {
		fmt.Println("flush:", err)
		os.Exit(1)
	}

	var pcm []byte
	first := time.Duration(0)
	idle := time.NewTimer(15 * time.Second)
collect:
	for {
		select {
		case chunk, ok := <-tts.Audio():
			if !ok {
				break collect
			}
			if first == 0 {
				first = time.Since(t1)
			}
			pcm = append(pcm, chunk...)
			idle.Reset(1500 * time.Millisecond)
		case <-idle.C:
			break collect
		}
	}
	_ = tts.Close()
	if e := tts.Err(); e != "" {
		fmt.Println("tts provider error:", e)
	}
	secs := float64(len(pcm)) / 32000
	fmt.Printf("tts: first audio after %v, %.2fs of audio in %v\n", first.Round(time.Millisecond), secs, time.Since(t1).Round(time.Millisecond))
	if len(pcm) == 0 {
		os.Exit(1)
	}
	if *out != "" {
		_ = os.WriteFile(*out, pcm, 0o644)
	}

	stt, err := modulate.Dial(ctx, modulate.Config{APIKey: strings.TrimSpace(os.Getenv("MODULATE_API_KEY"))})
	if err != nil {
		fmt.Println("stt dial:", err)
		os.Exit(1)
	}
	go func() {
		lead := make([]byte, 1920*10)
		clip := append(append(lead, pcm...), make([]byte, 1920*40)...)
		tick := time.NewTicker(60 * time.Millisecond)
		defer tick.Stop()
		for off := 0; off < len(clip); off += 1920 {
			_ = stt.Send(ctx, clip[off:min(off+1920, len(clip))])
			<-tick.C
		}
		_ = stt.Close()
	}()
	for ev := range stt.Events() {
		if ev.Kind == speech.Transcript && ev.Final {
			fmt.Printf("heard back [%s]: %s\n", ev.Language, ev.Text)
		}
	}
	if e := stt.Err(); e != "" {
		fmt.Println("stt provider error:", e)
	}
}
