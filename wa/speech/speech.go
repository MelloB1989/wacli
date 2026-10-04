// Package speech is the contract a call's speech providers meet.
//
// A call needs two things from outside: something that hears the caller and
// something that speaks for us. Which vendor does either is a deployment choice,
// so the session talks to these interfaces and nothing more specific.
//
// Audio in both directions is what a WhatsApp call already carries — signed
// 16-bit little-endian, 16 kHz, mono — so no implementation resamples at this
// boundary. A provider with a different native rate converts on its own side.
package speech

import "context"

// SampleRate is fixed by the call.
const SampleRate = 16000

// EventKind distinguishes what arrived from the transcriber.
type EventKind int

const (
	// SpeechStart is the caller beginning to talk. It is what triggers barge-in,
	// so it has to arrive fast: a transcript is far too late to pause playback on.
	SpeechStart EventKind = iota
	// SpeechEnd is the caller stopping.
	SpeechEnd
	// Transcript carries recognised words, partial or final.
	Transcript
)

// Event is one thing the transcriber reports.
type Event struct {
	Kind  EventKind
	Text  string
	Final bool
	// Language is the detected language code when the provider reports one.
	Language string
}

// STT hears the caller.
type STT interface {
	// Send streams a chunk of the caller's audio.
	Send(ctx context.Context, pcm []byte) error
	// Events yields what was heard until the provider closes.
	Events() <-chan Event
	Close() error
}

// TTS speaks for us.
type TTS interface {
	// Speak queues text to be synthesised.
	Speak(ctx context.Context, text string) error
	// Flush forces queued text out now, ending a turn.
	Flush(ctx context.Context) error
	// Audio yields synthesised PCM until the synthesiser closes.
	Audio() <-chan []byte
	// Err is the provider's reason for closing, if it gave one.
	Err() string
	Close() error
}

// TagSpeaker is a TTS that performs inline audio tags such as [laughs] instead of reading them aloud.
type TagSpeaker interface{ SupportsTags() bool }

// SupportsTags reports whether t performs inline audio tags.
func SupportsTags(t TTS) bool {
	ts, ok := t.(TagSpeaker)
	return ok && ts.SupportsTags()
}
