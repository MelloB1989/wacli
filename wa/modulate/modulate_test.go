package modulate

import (
	"encoding/binary"
	"math"
	"testing"

	"github.com/MelloB1989/wacli/wa/speech"
)

// tone is s16le PCM at 16 kHz with the given RMS level and length.
func tone(level float64, ms int) []byte {
	n := speech.SampleRate * ms / 1000
	out := make([]byte, n*2)
	amp := level * math.Sqrt2 * 32767
	for i := 0; i < n; i++ {
		s := int16(amp * math.Sin(2*math.Pi*220*float64(i)/speech.SampleRate))
		binary.LittleEndian.PutUint16(out[i*2:], uint16(s))
	}
	return out
}

func feedAll(v *vad, pcm []byte) []speech.EventKind {
	var out []speech.EventKind
	// 60 ms frames, as the call delivers them.
	for off := 0; off < len(pcm); off += 1920 {
		out = append(out, v.feed(pcm[off:min(off+1920, len(pcm))])...)
	}
	return out
}

func TestSilenceIsNotSpeech(t *testing.T) {
	// Real calls sit around 0.0002–0.003 RMS when nobody is talking.
	if got := feedAll(newVAD(), tone(0.002, 3000)); len(got) != 0 {
		t.Fatalf("silence produced %v", got)
	}
}

func TestSpeechStartsFastAndEnds(t *testing.T) {
	v := newVAD()
	pcm := append(append(tone(0.002, 1000), tone(0.05, 1500)...), tone(0.002, 1000)...)
	got := feedAll(v, pcm)
	if len(got) != 2 || got[0] != speech.SpeechStart || got[1] != speech.SpeechEnd {
		t.Fatalf("events = %v, want [start end]", got)
	}
}

// Barge-in pauses playback on SpeechStart, so it has to come within a frame or
// two of the caller opening their mouth.
func TestStartIsReportedWithinTwoFrames(t *testing.T) {
	v := newVAD()
	feedAll(v, tone(0.002, 1000))
	speechPCM := tone(0.05, 600)
	for i, off := 0, 0; off < len(speechPCM); i, off = i+1, off+1920 {
		if evs := v.feed(speechPCM[off:min(off+1920, len(speechPCM))]); len(evs) > 0 {
			if evs[0] != speech.SpeechStart {
				t.Fatalf("first event was %v", evs[0])
			}
			if i > 1 {
				t.Fatalf("start reported after %d frames (%d ms), want within 2", i+1, (i+1)*60)
			}
			return
		}
	}
	t.Fatal("no start reported")
}

// A short gap between words must not end the utterance.
func TestPauseBetweenWordsIsNotAnEnd(t *testing.T) {
	v := newVAD()
	pcm := append(append(append(tone(0.002, 500), tone(0.05, 500)...), tone(0.002, 250)...), tone(0.05, 500)...)
	got := feedAll(v, pcm)
	if len(got) != 1 || got[0] != speech.SpeechStart {
		t.Fatalf("events = %v, want a single start", got)
	}
}

// On a noisy line the floor rises, so steady noise stops reading as speech.
func TestFloorFollowsANoisyLine(t *testing.T) {
	v := newVAD()
	feedAll(v, tone(0.008, 4000))
	if v.floor < 0.006 {
		t.Fatalf("floor = %.4f, want it to have followed the noise", v.floor)
	}
	if got := feedAll(v, tone(0.008, 2000)); len(got) != 0 {
		t.Fatalf("steady noise produced %v", got)
	}
}

// Frames that do not divide into windows must not lose or corrupt samples.
func TestOddFrameSizesAreCarried(t *testing.T) {
	v := newVAD()
	pcm := append(append(tone(0.002, 700), tone(0.05, 900)...), tone(0.002, 800)...)
	var got []speech.EventKind
	for off := 0; off < len(pcm); off += 1000 {
		got = append(got, v.feed(pcm[off:min(off+1000, len(pcm))])...)
	}
	if len(got) != 2 {
		t.Fatalf("events = %v, want [start end]", got)
	}
}

func TestDecodeMessages(t *testing.T) {
	for name, tc := range map[string]struct {
		in      string
		ok      bool
		final   bool
		text    string
		lang    string
		stopped bool
	}{
		"utterance":         {`{"type":"utterance","utterance":{"text":" Hello there. ","language":"en","start_ms":0}}`, true, true, "Hello there.", "en", false},
		"english utterance": {`{"type":"utterance","utterance":{"text":"Hi","is_final":true}}`, true, true, "Hi", "", false},
		"partial":           {`{"type":"partial_utterance","partial_utterance":{"text":"Hel","is_final":false}}`, true, false, "Hel", "", false},
		"empty utterance":   {`{"type":"utterance","utterance":{"text":"  "}}`, false, false, "", "", false},
		"done":              {`{"type":"done","duration_ms":1200}`, false, false, "", "", false},
		"error":             {`{"type":"error","error":"Invalid audio_format"}`, false, false, "", "", true},
		"garbage":           {`not json`, false, false, "", "", false},
	} {
		ev, ok, stop := decode([]byte(tc.in))
		if ok != tc.ok || (stop != "") != tc.stopped {
			t.Errorf("%s: ok=%v stop=%q", name, ok, stop)
			continue
		}
		if ok && (ev.Final != tc.final || ev.Text != tc.text || ev.Language != tc.lang || ev.Kind != speech.Transcript) {
			t.Errorf("%s: got %+v", name, ev)
		}
	}
}

func TestKeyNeverLeaksIntoErrors(t *testing.T) {
	err := scrub(errTest("dial wss://x?api_key=SECRET123 failed"), "SECRET123")
	if err.Error() != "dial wss://x?api_key=<redacted> failed" {
		t.Fatalf("scrubbed = %q", err)
	}
}

type errTest string

func (e errTest) Error() string { return string(e) }
