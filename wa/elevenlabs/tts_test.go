package elevenlabs

import (
	"encoding/base64"
	"testing"
)

func audioMsg(b []byte) []byte {
	return []byte(`{"audio":"` + base64.StdEncoding.EncodeToString(b) + `"}`)
}

// PCM split on an odd byte shifts every following sample by half a sample,
// which turns the rest of the reply into noise.
func TestOddChunksStaySampleAligned(t *testing.T) {
	tts := &TTS{}
	a, _, _ := tts.decode(audioMsg([]byte{1, 2, 3}))
	b, _, _ := tts.decode(audioMsg([]byte{4, 5, 6}))
	if len(a)%2 != 0 || len(b)%2 != 0 {
		t.Fatalf("chunks of %d and %d bytes are not whole samples", len(a), len(b))
	}
	got := append(a, b...)
	want := []byte{1, 2, 3, 4, 5, 6}
	if string(got) != string(want) {
		t.Fatalf("reassembled %v, want %v", got, want)
	}
}

func TestFinalIsReported(t *testing.T) {
	tts := &TTS{}
	if _, final, problem := tts.decode([]byte(`{"isFinal":true,"audio":null}`)); !final || problem != "" {
		t.Fatalf("final=%v problem=%q", final, problem)
	}
}

// The refusal that stopped Jean on the free tier arrives as a message, not an
// HTTP status, and has to surface as the reason rather than as silence.
func TestRefusalIsReported(t *testing.T) {
	tts := &TTS{}
	_, _, problem := tts.decode([]byte(`{"message":"Free users cannot use library voices via the API.","error":"payment_required","code":1008}`))
	if problem == "" {
		t.Fatal("a refusal decoded as nothing")
	}
}

func TestGarbageIsIgnored(t *testing.T) {
	tts := &TTS{}
	if pcm, final, problem := tts.decode([]byte(`nonsense`)); pcm != nil || final || problem != "" {
		t.Fatalf("garbage decoded as pcm=%v final=%v problem=%q", pcm, final, problem)
	}
}
