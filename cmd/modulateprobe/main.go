// modulateprobe streams a raw s16le 16 kHz clip to Modulate at real-time pace,
// as a call would, and reports when each event lands relative to the end of
// the speech — the number that decides how long a caller waits for a reply.
//
//	MODULATE_API_KEY=… go run ./cmd/modulateprobe -in clip.s16le -speech-end 8.88 [-url …]
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/MelloB1989/wacli/wa/modulate"
	"github.com/MelloB1989/wacli/wa/speech"
)

func main() {
	in := flag.String("in", "", "raw s16le 16 kHz mono clip")
	endpoint := flag.String("url", "", "endpoint (default multilingual)")
	speechEnd := flag.Float64("speech-end", 0, "seconds into the clip where speech ends")
	terms := flag.String("terms", "", "comma-separated custom vocabulary")
	lang := flag.String("lang", "", "language hint")
	flag.Parse()

	pcm, err := os.ReadFile(*in)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	var vocab []string
	for _, t := range strings.Split(*terms, ",") {
		if t = strings.TrimSpace(t); t != "" {
			vocab = append(vocab, t)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	start := time.Now()
	stt, err := modulate.Dial(ctx, modulate.Config{
		APIKey: strings.TrimSpace(os.Getenv("MODULATE_API_KEY")), URL: *endpoint, Terms: vocab, Language: *lang,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "dial:", err)
		os.Exit(1)
	}
	fmt.Printf("connected in %v\n", time.Since(start).Round(time.Millisecond))

	streamStart := time.Now()
	go func() {
		const frame = 1920 // 60 ms, what a call delivers
		tick := time.NewTicker(60 * time.Millisecond)
		defer tick.Stop()
		for off := 0; off < len(pcm); off += frame {
			end := min(off+frame, len(pcm))
			if err := stt.Send(ctx, pcm[off:end]); err != nil {
				fmt.Println("send:", err)
				return
			}
			<-tick.C
		}
		// Keep the line open as a call would, with silence, so late finals
		// can arrive.
		silence := make([]byte, frame)
		for i := 0; i < 50; i++ {
			_ = stt.Send(ctx, silence)
			<-tick.C
		}
		_ = stt.Close()
	}()

	names := map[speech.EventKind]string{speech.SpeechStart: "SPEECH-START", speech.SpeechEnd: "SPEECH-END", speech.Transcript: "TRANSCRIPT"}
	for ev := range stt.Events() {
		at := time.Since(streamStart).Seconds()
		label := names[ev.Kind]
		if ev.Kind == speech.Transcript && !ev.Final {
			label = "partial"
		}
		rel := ""
		if *speechEnd > 0 {
			rel = fmt.Sprintf(" (%+.2fs vs speech end)", at-*speechEnd)
		}
		fmt.Printf("%6.2fs%s %-12s %s %s\n", at, rel, label, ev.Language, ev.Text)
	}
	if e := stt.Err(); e != "" {
		fmt.Println("provider error:", e)
	}
}
