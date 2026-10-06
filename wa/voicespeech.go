package wa

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/MelloB1989/wacli/wa/elevenlabs"
	"github.com/MelloB1989/wacli/wa/modulate"
	"github.com/MelloB1989/wacli/wa/sarvam"
	"github.com/MelloB1989/wacli/wa/speech"
)

// Who hears the caller and who speaks for us.
//
// Each direction is chosen from the environment, in order of preference, and
// the call only fails when no provider can serve it at all:
//
//	hearing:  Modulate (MODULATE_API_KEY), then Sarvam (SARVAM_API_KEY)
//	speaking: ElevenLabs (ELEVENLABS_API_KEY + ELEVENLABS_VOICE_ID), then Sarvam
//
// Speaking falls back mid-call as well as at the start. ElevenLabs accepts the
// connection for a voice the account may not use and refuses only once text is
// sent, so a failure can only be seen after the first sentence has been lost.

const (
	providerModulate   = "modulate"
	providerElevenLabs = "elevenlabs"
	providerSarvam     = "sarvam"

	// refusalCooldown is how long a provider that refused on grounds that will
	// not fix themselves — payment, quota, a bad key — is skipped for new
	// calls. Without it every call would lose its greeting to the same refusal.
	refusalCooldown = 15 * time.Minute
)

var (
	refusedMu    sync.Mutex
	refusedUntil = map[string]time.Time{}
)

func env(k string) string { return strings.TrimSpace(os.Getenv(k)) }

// speechConfigured reports whether a spoken call can be held at all.
func speechConfigured() error {
	hear := env("MODULATE_API_KEY") != "" || sarvamAPIKey() != ""
	speak := elevenLabsConfigured() || sarvamAPIKey() != ""
	switch {
	case !hear && !speak:
		return errors.New("no speech providers configured: set MODULATE_API_KEY and ELEVENLABS_API_KEY/ELEVENLABS_VOICE_ID, or SARVAM_API_KEY")
	case !hear:
		return errors.New("nothing can hear the caller: set MODULATE_API_KEY or SARVAM_API_KEY")
	case !speak:
		return errors.New("nothing can speak: set ELEVENLABS_API_KEY and ELEVENLABS_VOICE_ID, or SARVAM_API_KEY")
	}
	return nil
}

func elevenLabsConfigured() bool {
	return env("ELEVENLABS_API_KEY") != "" && env("ELEVENLABS_VOICE_ID") != ""
}

// dialSTT opens transcription for a call.
func dialSTT(ctx context.Context, language string) (speech.STT, string, error) {
	var errs []string
	if key := env("MODULATE_API_KEY"); key != "" {
		s, err := modulate.Dial(ctx, modulate.Config{
			APIKey:   key,
			URL:      env("WACLI_MODULATE_URL"),
			Language: sttLanguageHint(language),
			Terms:    sttTerms(),
		})
		if err == nil {
			return s, providerModulate, nil
		}
		errs = append(errs, err.Error())
	}
	if key := sarvamAPIKey(); key != "" {
		s, err := sarvam.DialSTT(ctx, sarvam.Config{APIKey: key}, language)
		if err == nil {
			return s, providerSarvam, nil
		}
		errs = append(errs, err.Error())
	}
	if len(errs) == 0 {
		return nil, "", errors.New("no transcription provider configured")
	}
	return nil, "", errors.New(strings.Join(errs, "; "))
}

// ttsDialer is the seam a replacement synthesiser is dialled through, so the
// fallback can be exercised without either vendor.
var ttsDialer = dialTTS

// dialTTS opens synthesis for a call, skipping any provider still in its
// refusal cooldown.
func dialTTS(ctx context.Context, language, voice string) (speech.TTS, string, error) {
	var errs []string
	if elevenLabsConfigured() && !refused(providerElevenLabs) {
		t, err := elevenlabs.Dial(ctx, elevenlabs.Config{
			APIKey:  env("ELEVENLABS_API_KEY"),
			VoiceID: env("ELEVENLABS_VOICE_ID"),
			Model:   env("ELEVENLABS_MODEL"),
		})
		if err == nil {
			return t, providerElevenLabs, nil
		}
		errs = append(errs, err.Error())
	}
	if key := sarvamAPIKey(); key != "" {
		// voice names a Sarvam speaker only when it is not an ElevenLabs id;
		// handing one to Sarvam is a rejected config and a silent call.
		speaker := voice
		if speaker == env("ELEVENLABS_VOICE_ID") {
			speaker = ""
		}
		t, err := sarvam.DialTTS(ctx, sarvam.Config{APIKey: key}, language, speaker, 0)
		if err == nil {
			return t, providerSarvam, nil
		}
		errs = append(errs, err.Error())
	}
	if len(errs) == 0 {
		return nil, "", errors.New("no synthesis provider configured")
	}
	return nil, "", errors.New(strings.Join(errs, "; "))
}

// noteRefusal records a provider's reason for closing, and puts it in cooldown
// when that reason will not clear by itself. Reports whether it did.
func noteRefusal(provider, reason string) bool {
	if reason == "" || !permanent(reason) {
		return false
	}
	refusedMu.Lock()
	refusedUntil[provider] = time.Now().Add(refusalCooldown)
	refusedMu.Unlock()
	return true
}

func refused(provider string) bool {
	refusedMu.Lock()
	defer refusedMu.Unlock()
	return time.Now().Before(refusedUntil[provider])
}

// permanent recognises refusals a retry will not fix.
func permanent(reason string) bool {
	r := strings.ToLower(reason)
	for _, marker := range []string{
		"payment_required", "quota", "upgrade", "unauthorized", "invalid api key",
		"invalid_api_key", "voice_not_found", "not found", "credits", "limit",
	} {
		if strings.Contains(r, marker) {
			return true
		}
	}
	return false
}

// sttLanguageHint turns the call's language into a transcription hint.
//
// Left to detect on its own, Modulate heard Hindi spoken in an American voice
// as Punjabi and wrote it in Gurmukhi. With a Hindi hint the same audio comes
// back in Devanagari, and English sentences still come back as English — so for
// calls in India the hint is Hindi whatever the call's nominal language.
// WACLI_STT_LANGUAGE overrides it; "auto" turns the hint off.
func sttLanguageHint(callLanguage string) string {
	switch v := strings.ToLower(env("WACLI_STT_LANGUAGE")); v {
	case "auto":
		return ""
	case "":
	default:
		return v
	}
	l := strings.ToLower(strings.TrimSpace(callLanguage))
	if strings.HasSuffix(l, "-in") || l == "hi" {
		return "hi"
	}
	if i := strings.IndexByte(l, '-'); i > 0 {
		return l[:i]
	}
	return l
}

// sttTerms is the vocabulary transcription is biased toward: names it has no
// way to know, which are exactly the words a call is about.
func sttTerms() []string {
	raw := env("WACLI_STT_TERMS")
	if raw == "" {
		return nil
	}
	var out []string
	for _, t := range strings.Split(raw, ",") {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// ttsModel names the synthesis model for the recording, where the provider has one.
func ttsModel(provider string) string {
	if provider == providerElevenLabs {
		return env("ELEVENLABS_MODEL")
	}
	return ""
}
