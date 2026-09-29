// Package modulate transcribes a call with Modulate's streaming speech-to-text.
//
// Audio goes up as raw s16le at 16 kHz mono — Modulate's native format, which
// skips its decoder entirely and is the lowest-latency path it offers. Settled
// transcripts come back as `utterance` messages at each pause.
//
// Two endpoints matter here and they are not interchangeable. The multilingual
// one covers a hundred languages, Hindi among them, and detects the language per
// utterance; the fast multilingual one covers twenty-five European languages
// only and its own docs warn that Hindi is transcribed unreliably. Calls here
// switch between English and Hindi mid-sentence, so the default is the one that
// can hear both.
package modulate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/MelloB1989/wacli/wa/speech"
)

const (
	// Multilingual is Velma-2 streaming: 100 languages, per-utterance language
	// detection, segmentation at pauses built in.
	Multilingual = "wss://platform.modulate.ai/api/velma-2-stt-streaming"
	// EnglishFast is the low-latency English-only endpoint. It segments only
	// when asked to, so endpointing is always requested for it.
	EnglishFast = "wss://platform.modulate.ai/api/velma-2-stt-streaming-english-v2"

	dialTimeout  = 10 * time.Second
	writeTimeout = 5 * time.Second
	readLimit    = 1 << 20
)

// Config selects the endpoint and what it is told up front.
type Config struct {
	APIKey string
	// URL is the endpoint; empty means Multilingual.
	URL string
	// Language is an optional ISO 639-1 hint for the multilingual endpoint.
	// Empty lets it detect each utterance, which is what code-switched speech
	// needs: a fixed hint of "hi" or "en" mishears the other half.
	Language string
	// Terms biases recognition toward names the model has no reason to know —
	// the people and products a call is actually about.
	Terms []string
}

// STT is one call's transcription socket.
type STT struct {
	conn *websocket.Conn
	vad  *vad

	mu     sync.Mutex // guards failed
	failed string

	// emitMu is held for reading across every send and for writing to close,
	// so the channel is never closed under a sender. done is closed first,
	// which is what lets a blocked sender let go.
	emitMu sync.RWMutex
	events chan speech.Event
	closed bool
	done   chan struct{}
	once   sync.Once
}

var _ speech.STT = (*STT)(nil)

// message is anything the server sends. Both endpoints use these shapes; the
// multilingual one adds language and a UUID to each utterance.
type message struct {
	Type      string `json:"type"`
	Utterance struct {
		Text     string `json:"text"`
		Language string `json:"language"`
	} `json:"utterance"`
	Partial struct {
		Text string `json:"text"`
	} `json:"partial_utterance"`
	Error string `json:"error"`
}

// Dial opens a transcription socket for one call.
func Dial(ctx context.Context, cfg Config) (*STT, error) {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("modulate: api key is required")
	}
	endpoint := cfg.URL
	if endpoint == "" {
		endpoint = Multilingual
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("modulate: endpoint: %w", err)
	}
	multilingual := !strings.Contains(u.Path, "english")

	q := u.Query()
	q.Set("api_key", cfg.APIKey)
	q.Set("audio_format", "s16le")
	q.Set("sample_rate", strconv.Itoa(speech.SampleRate))
	q.Set("num_channels", "1")
	if multilingual {
		// Diarization is on by default here and costs seconds of latency. A
		// call has one far-end speaker; there is nothing to label.
		q.Set("speaker_diarization", "false")
		if cfg.Language != "" {
			q.Set("language", cfg.Language)
		}
	} else {
		q.Set("endpointing", "true")
	}
	u.RawQuery = q.Encode()

	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	conn, _, err := websocket.Dial(dctx, u.String(), nil)
	if err != nil {
		// The URL carries the key; never let it into an error message.
		return nil, fmt.Errorf("modulate: dial %s: %w", redact(u), scrub(err, cfg.APIKey))
	}
	conn.SetReadLimit(readLimit)

	// Custom vocabulary rides in the optional first-frame configuration, which
	// only the multilingual endpoint accepts. It must precede any audio: a
	// binary first frame is taken as audio and the chance to configure is gone.
	if multilingual && len(cfg.Terms) > 0 {
		frame, err := json.Marshal(map[string]any{"custom_terms": cfg.Terms})
		if err == nil {
			wctx, cancel := context.WithTimeout(ctx, writeTimeout)
			err = conn.Write(wctx, websocket.MessageText, frame)
			cancel()
		}
		if err != nil {
			conn.CloseNow()
			return nil, fmt.Errorf("modulate: configure: %w", err)
		}
	}

	s := &STT{
		conn:   conn,
		vad:    newVAD(),
		events: make(chan speech.Event, 64),
		done:   make(chan struct{}),
	}
	go s.read(ctx)
	return s, nil
}

// Send streams caller audio up and reports any speech start or end it contained.
//
// Detection runs before the write so a start is reported even if the socket is
// momentarily slow: pausing our own voice must never wait on the network.
func (s *STT) Send(ctx context.Context, pcm []byte) error {
	for _, kind := range s.vad.feed(pcm) {
		s.emit(speech.Event{Kind: kind})
	}
	wctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return s.conn.Write(wctx, websocket.MessageBinary, pcm)
}

// Events yields what was heard until the socket closes.
func (s *STT) Events() <-chan speech.Event { return s.events }

// Err is the provider's reason for closing, if it gave one.
func (s *STT) Err() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failed
}

func (s *STT) read(ctx context.Context) {
	defer s.finish()
	for {
		_, data, err := s.conn.Read(ctx)
		if err != nil {
			if s.Err() == "" {
				if status := websocket.CloseStatus(err); status != -1 && status != websocket.StatusNormalClosure {
					s.fail(closeReason(status))
				}
			}
			return
		}
		ev, ok, stop := decode(data)
		if stop != "" {
			s.fail(stop)
			return
		}
		if ok {
			s.emit(ev)
		}
	}
}

// decode turns one server message into an event. stop is set when the server
// reports an error, after which it closes.
func decode(data []byte) (ev speech.Event, ok bool, stop string) {
	var m message
	if err := json.Unmarshal(data, &m); err != nil {
		return ev, false, ""
	}
	switch m.Type {
	case "utterance":
		text := strings.TrimSpace(m.Utterance.Text)
		if text == "" {
			return ev, false, ""
		}
		return speech.Event{Kind: speech.Transcript, Text: text, Final: true, Language: m.Utterance.Language}, true, ""
	case "partial_utterance":
		text := strings.TrimSpace(m.Partial.Text)
		if text == "" {
			return ev, false, ""
		}
		return speech.Event{Kind: speech.Transcript, Text: text}, true, ""
	case "error":
		if m.Error == "" {
			m.Error = "unspecified error"
		}
		return ev, false, m.Error
	}
	return ev, false, ""
}

// emit delivers an event unless the socket has closed. It blocks rather than
// drops: a lost end-of-speech leaves the session thinking the caller is still
// talking, and a lost transcript is a lost sentence.
func (s *STT) emit(ev speech.Event) {
	s.emitMu.RLock()
	defer s.emitMu.RUnlock()
	if s.closed {
		return
	}
	select {
	case s.events <- ev:
	case <-s.done:
	}
}

func (s *STT) fail(reason string) {
	s.mu.Lock()
	if s.failed == "" {
		s.failed = reason
	}
	s.mu.Unlock()
}

// finish closes the event stream exactly once, after which emit is a no-op.
func (s *STT) finish() {
	s.once.Do(func() {
		close(s.done)
		s.emitMu.Lock()
		s.closed = true
		close(s.events)
		s.emitMu.Unlock()
	})
}

// Close ends the stream. Nothing more will be transcribed.
func (s *STT) Close() error {
	return s.conn.Close(websocket.StatusNormalClosure, "")
}

// closeReason names the close codes that mean something to the operator.
func closeReason(status websocket.StatusCode) string {
	switch status {
	case 4001:
		return "the Modulate API key is missing or invalid"
	case 4002:
		return "audio did not match the declared format"
	case 4004:
		return "the API key has no access to this model"
	case 4029:
		return "Modulate account is out of credits"
	case 4030:
		return "too many concurrent Modulate connections"
	case 4031:
		return "Modulate monthly usage limit reached"
	case 1013:
		return "Modulate is at capacity; retry"
	case 1003:
		return "Modulate rejected the connection parameters"
	}
	return fmt.Sprintf("closed with status %d", status)
}

// redact drops the query string, which carries the key.
func redact(u *url.URL) string {
	c := *u
	c.RawQuery = ""
	return c.String()
}

// scrub removes the key from an error that may have quoted the URL.
func scrub(err error, key string) error {
	if key == "" {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), key, "<redacted>"))
}
