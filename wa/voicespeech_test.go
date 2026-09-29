package wa

import (
	"testing"
	"time"
)

func TestPermanentRefusals(t *testing.T) {
	for reason, want := range map[string]bool{
		"payment_required Free users cannot use library voices via the API. Please upgrade": true,
		"quota_exceeded":                   true,
		"closed (4001): invalid api key":   true,
		"closed: connection reset by peer": false,
		"closed (1011): internal error":    false,
		"":                                 false,
	} {
		if got := permanent(reason); got != want {
			t.Errorf("permanent(%q) = %v, want %v", reason, got, want)
		}
	}
}

// A refused provider is skipped for new calls, or every call would lose its
// greeting to the same refusal. A transient failure is not held against it.
func TestRefusalCooldown(t *testing.T) {
	refusedMu.Lock()
	refusedUntil = map[string]time.Time{}
	refusedMu.Unlock()

	if noteRefusal(providerElevenLabs, "closed: connection reset") {
		t.Fatal("a transient failure put the provider in cooldown")
	}
	if refused(providerElevenLabs) {
		t.Fatal("provider is skipped after a transient failure")
	}
	if !noteRefusal(providerElevenLabs, "payment_required") {
		t.Fatal("a payment refusal was not recorded")
	}
	if !refused(providerElevenLabs) {
		t.Fatal("provider is not skipped after a payment refusal")
	}
	if refused(providerSarvam) {
		t.Fatal("one provider's refusal leaked to another")
	}
}

// Hindi spoken in an American voice came back as Punjabi in Gurmukhi until the
// hint was set; English still came back as English with it.
func TestLanguageHint(t *testing.T) {
	for call, want := range map[string]string{"en-IN": "hi", "hi-IN": "hi", "hi": "hi", "en-US": "en", "fr": "fr", "": ""} {
		t.Setenv("WACLI_STT_LANGUAGE", "")
		if got := sttLanguageHint(call); got != want {
			t.Errorf("hint(%q) = %q, want %q", call, got, want)
		}
	}
	t.Setenv("WACLI_STT_LANGUAGE", "auto")
	if got := sttLanguageHint("en-IN"); got != "" {
		t.Errorf("auto should turn the hint off, got %q", got)
	}
	t.Setenv("WACLI_STT_LANGUAGE", "EN")
	if got := sttLanguageHint("en-IN"); got != "en" {
		t.Errorf("override = %q, want en", got)
	}
}

func TestSpeechConfigured(t *testing.T) {
	for _, k := range []string{"MODULATE_API_KEY", "SARVAM_API_KEY", "ELEVENLABS_API_KEY", "ELEVENLABS_VOICE_ID"} {
		t.Setenv(k, "")
	}
	if speechConfigured() == nil {
		t.Fatal("no providers should not be a working configuration")
	}
	t.Setenv("MODULATE_API_KEY", "m")
	if speechConfigured() == nil {
		t.Fatal("hearing without speaking should not be a working configuration")
	}
	t.Setenv("ELEVENLABS_API_KEY", "e")
	if speechConfigured() == nil {
		t.Fatal("an ElevenLabs key without a voice id cannot speak")
	}
	t.Setenv("ELEVENLABS_VOICE_ID", "v")
	if err := speechConfigured(); err != nil {
		t.Fatalf("Modulate + ElevenLabs should be enough: %v", err)
	}
	t.Setenv("MODULATE_API_KEY", "")
	t.Setenv("ELEVENLABS_API_KEY", "")
	t.Setenv("SARVAM_API_KEY", "s")
	if err := speechConfigured(); err != nil {
		t.Fatalf("Sarvam alone serves both directions: %v", err)
	}
}

func TestTermsAreParsed(t *testing.T) {
	t.Setenv("WACLI_STT_TERMS", " KARMAX, Kartik ,,CampX ")
	got := sttTerms()
	if len(got) != 3 || got[0] != "KARMAX" || got[1] != "Kartik" || got[2] != "CampX" {
		t.Fatalf("terms = %#v", got)
	}
}
