package modulate

import (
	"encoding/binary"
	"math"

	"github.com/MelloB1989/wacli/wa/speech"
)

// Voice activity, detected here rather than asked of the provider.
//
// Barge-in has to pause playback the moment the caller starts talking. Modulate
// reports no voice activity at all, and its partial transcripts arrive every
// second and a half — a sentence of ours would play right over the caller before
// the first one landed. The audio is already passing through this process on its
// way up, so the cheapest and fastest detector is the one that reads it here.
//
// Energy with an adaptive floor. Measured on real calls, silence sits around
// 0.0002–0.003 RMS and speech above 0.03, so a threshold a few times the floor
// separates them with room to spare, and following the floor copes with a line
// that is noisier than those were. The session already treats a start as
// provisional — playback pauses, and only a sound that lasts past its confirm
// window counts as an interruption — so this errs toward reporting early.

const (
	// windowSamples is 20 ms, the unit every decision is made on.
	windowSamples = speech.SampleRate / 50

	// Thresholds are RMS normalised to 0..1, never lower than the fixed minima
	// however quiet the line: a dead-silent floor would make breath count as speech.
	onRatio, onMin   = 4.0, 0.012
	offRatio, offMin = 2.5, 0.007

	// startWindows of sound make a start (60 ms); endWindows of quiet make an
	// end (500 ms), long enough to ride over the gaps between words.
	startWindows = 3
	endWindows   = 25

	initialFloor = 0.002
	floorMin     = 0.0005
	// floorAdapt is how fast the floor follows the line while nobody is talking.
	floorAdapt = 0.05
)

// vad turns a stream of PCM into speech starts and ends.
type vad struct {
	floor    float64
	talking  bool
	loud     int
	quiet    int
	leftover []byte
}

func newVAD() *vad { return &vad{floor: initialFloor} }

// feed consumes audio and returns the transitions it contained, in order.
func (v *vad) feed(pcm []byte) []speech.EventKind {
	buf := pcm
	if len(v.leftover) > 0 {
		buf = append(v.leftover, pcm...)
		v.leftover = nil
	}
	var out []speech.EventKind
	const windowBytes = windowSamples * 2
	for len(buf) >= windowBytes {
		if ev, ok := v.window(rms(buf[:windowBytes])); ok {
			out = append(out, ev)
		}
		buf = buf[windowBytes:]
	}
	if len(buf) > 0 {
		v.leftover = append([]byte(nil), buf...)
	}
	return out
}

func (v *vad) window(level float64) (speech.EventKind, bool) {
	on := math.Max(onMin, v.floor*onRatio)
	off := math.Max(offMin, v.floor*offRatio)

	if !v.talking {
		if level >= on {
			v.loud++
			if v.loud >= startWindows {
				v.talking, v.loud, v.quiet = true, 0, 0
				return speech.SpeechStart, true
			}
			return 0, false
		}
		v.loud = 0
		// The floor learns only from quiet, or speech would teach it that
		// speech is normal and raise the bar until nothing crossed it.
		v.floor = math.Max(floorMin, v.floor+(level-v.floor)*floorAdapt)
		return 0, false
	}

	if level < off {
		v.quiet++
		if v.quiet >= endWindows {
			v.talking, v.quiet = false, 0
			return speech.SpeechEnd, true
		}
		return 0, false
	}
	v.quiet = 0
	return 0, false
}

// rms is the level of s16le PCM, normalised to 0..1.
func rms(pcm []byte) float64 {
	n := len(pcm) / 2
	if n == 0 {
		return 0
	}
	var sum float64
	for i := 0; i < n; i++ {
		s := float64(int16(binary.LittleEndian.Uint16(pcm[i*2:]))) / 32768
		sum += s * s
	}
	return math.Sqrt(sum / float64(n))
}
