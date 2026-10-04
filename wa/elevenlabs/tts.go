// Package elevenlabs speaks for a call through ElevenLabs' streaming synthesis.
//
// One socket per call: text goes in as it is produced, raw PCM comes back as it
// is generated. pcm_16000 is requested because it is exactly what the call
// carries — s16le, 16 kHz, mono — so the audio goes to the caller untouched.
//
// Three behaviours of the socket shape this file, none of them guessable:
//   - Text must end in a space, or the last word is held back waiting for the
//     next one.
//   - An EMPTY text message ends the stream and closes the socket. A flush is
//     therefore a space with flush set, never an empty string.
//   - The socket closes itself after inactivity_timeout seconds without input,
//     capped at 180. A call can easily sit quiet that long while the caller
//     talks, so a keepalive holds it open.
package elevenlabs

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/MelloB1989/wacli/wa/speech"
)

const (
	// DefaultModel is Flash v2.5: the lowest-latency model, and multilingual,
	// so a Hindi reply is spoken in Hindi by the same voice.
	DefaultModel = "eleven_flash_v2_5"
	defaultBase  = "wss://api.elevenlabs.io"

	dialTimeout  = 10 * time.Second
	writeTimeout = 5 * time.Second
	readLimit    = 1 << 22

	// inactivitySeconds is the server's idle limit, set to its maximum.
	inactivitySeconds = 180
	// keepaliveEvery stays well inside it.
	keepaliveEvery = 20 * time.Second
)

// dialogueKeepaliveEvery is under the dialogue socket's fixed 20 s idle limit.
var dialogueKeepaliveEvery = 6 * time.Second

// Config selects the voice and how it sounds.
type Config struct {
	APIKey  string
	VoiceID string
	// Model defaults to DefaultModel.
	Model string
	// BaseURL overrides the API host, for data-residency endpoints.
	BaseURL string
	// Language is an optional ISO 639-1 hint. Left empty the model reads the
	// language off the text, which is right for code-switched replies.
	Language string
	// Stability, Similarity and Speed tune the voice; zero keeps the defaults.
	Stability  float64
	Similarity float64
	Speed      float64
}

// UsesDialogue reports whether a model is served only by the text-to-dialogue
// socket (v3 and v4 families), which also performs inline audio tags.
func UsesDialogue(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	return strings.HasPrefix(m, "eleven_v3") || strings.HasPrefix(m, "eleven_v4")
}

// TTS is one call's synthesis socket.
type TTS struct {
	conn *websocket.Conn
	// dialogue selects the text-to-dialogue protocol; voice is its voice id.
	dialogue bool
	voice    string
	audio    chan []byte

	wmu      sync.Mutex // serialises writes: speech, flushes and keepalives share the socket
	lastSend time.Time

	mu     sync.Mutex
	failed string
	carry  []byte // an odd trailing byte, held until its pair arrives

	stop chan struct{}
	once sync.Once
}

var _ speech.TTS = (*TTS)(nil)

type voiceSettings struct {
	Stability       float64 `json:"stability,omitempty"`
	SimilarityBoost float64 `json:"similarity_boost,omitempty"`
	Speed           float64 `json:"speed,omitempty"`
}

// dialogueInput is one spoken input on the dialogue socket.
type dialogueInput struct {
	Text    string `json:"text"`
	VoiceID string `json:"voice_id"`
}

// dialogueOut is every message sent on the dialogue socket.
type dialogueOut struct {
	Voices      []string        `json:"voices,omitempty"`
	Inputs      []dialogueInput `json:"inputs,omitempty"`
	Flush       bool            `json:"flush,omitempty"`
	CloseSocket bool            `json:"close_socket,omitempty"`
	KeepAlive   bool            `json:"keep_alive,omitempty"`
}

type outbound struct {
	Text          string         `json:"text"`
	Flush         bool           `json:"flush,omitempty"`
	VoiceSettings *voiceSettings `json:"voice_settings,omitempty"`
	// GenerationConfig is sent once, at the start.
	GenerationConfig map[string]any `json:"generation_config,omitempty"`
}

type inbound struct {
	Audio   string `json:"audio"`
	IsFinal bool   `json:"isFinal"`
	// IsFinalSnake is the dialogue socket's spelling.
	IsFinalSnake bool   `json:"is_final"`
	Error        string `json:"error"`
	Message      string `json:"message"`
	Code         any    `json:"code"`
}

// Dial opens a synthesis socket for one call.
func Dial(ctx context.Context, cfg Config) (*TTS, error) {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("elevenlabs: api key is required")
	}
	if strings.TrimSpace(cfg.VoiceID) == "" {
		return nil, errors.New("elevenlabs: voice id is required")
	}
	model := cfg.Model
	if model == "" {
		model = DefaultModel
	}
	base := strings.TrimRight(cfg.BaseURL, "/")
	if base == "" {
		base = defaultBase
	}

	q := url.Values{}
	q.Set("model_id", model)
	q.Set("output_format", "pcm_16000")
	q.Set("inactivity_timeout", fmt.Sprint(inactivitySeconds))
	if cfg.Language != "" {
		q.Set("language_code", cfg.Language)
	}
	dialogue := UsesDialogue(model)
	endpoint := fmt.Sprintf("%s/v1/text-to-speech/%s/stream-input?%s", base, url.PathEscape(cfg.VoiceID), q.Encode())
	if dialogue {
		q.Del("inactivity_timeout")
		q.Del("language_code")
		endpoint = fmt.Sprintf("%s/v1/text-to-dialogue/stream-input?%s", base, q.Encode())
	}

	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	// The key goes in a header, so it is never part of a URL that could end up
	// in a log line or an error message.
	conn, _, err := websocket.Dial(dctx, endpoint, &websocket.DialOptions{
		HTTPHeader: http.Header{"xi-api-key": []string{cfg.APIKey}},
	})
	if err != nil {
		return nil, fmt.Errorf("elevenlabs: dial: %w", err)
	}
	conn.SetReadLimit(readLimit)

	t := &TTS{conn: conn, audio: make(chan []byte, 256), stop: make(chan struct{}),
		dialogue: dialogue, voice: cfg.VoiceID}
	if dialogue {
		if err := t.writeRaw(ctx, dialogueOut{Voices: []string{cfg.VoiceID}}); err != nil {
			conn.CloseNow()
			return nil, fmt.Errorf("elevenlabs: open dialogue stream: %w", err)
		}
		go t.read(ctx)
		go t.keepalive(ctx)
		return t, nil
	}

	// The first message opens the stream and carries the settings. Its text is
	// a single space, which the protocol requires and which says nothing.
	init := outbound{Text: " ",
		// A short schedule gets the first audio out sooner. Replies here are
		// flushed a sentence at a time anyway, so this mainly matters when a
		// long sentence is still arriving.
		GenerationConfig: map[string]any{"chunk_length_schedule": []int{50, 90, 120, 150}},
	}
	if cfg.Stability > 0 || cfg.Similarity > 0 || cfg.Speed > 0 {
		init.VoiceSettings = &voiceSettings{Stability: cfg.Stability, SimilarityBoost: cfg.Similarity, Speed: cfg.Speed}
	}
	if err := t.write(ctx, init); err != nil {
		conn.CloseNow()
		return nil, fmt.Errorf("elevenlabs: open stream: %w", err)
	}

	go t.read(ctx)
	go t.keepalive(ctx)
	return t, nil
}

// Speak queues text. It is generated when enough has arrived or on Flush.
func (t *TTS) Speak(ctx context.Context, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		// An empty message would END the stream. Nothing to say is nothing to send.
		return nil
	}
	if f := t.Err(); f != "" {
		return errors.New("elevenlabs: " + f)
	}
	if t.dialogue {
		return t.writeRaw(ctx, dialogueOut{Inputs: []dialogueInput{{Text: text + " ", VoiceID: t.voice}}})
	}
	return t.write(ctx, outbound{Text: text + " "})
}

// SupportsTags reports whether inline audio tags like [laughs] are performed rather than read aloud.
func (t *TTS) SupportsTags() bool { return t.dialogue }

// Flush generates whatever is queued now, ending a turn.
func (t *TTS) Flush(ctx context.Context) error {
	if f := t.Err(); f != "" {
		return errors.New("elevenlabs: " + f)
	}
	if t.dialogue {
		return t.writeRaw(ctx, dialogueOut{Inputs: []dialogueInput{{Text: " ", VoiceID: t.voice}}, Flush: true})
	}
	return t.write(ctx, outbound{Text: " ", Flush: true})
}

// Audio yields s16le 16 kHz PCM until the socket closes.
func (t *TTS) Audio() <-chan []byte { return t.audio }

// Err is ElevenLabs' reason for closing, if it gave one.
func (t *TTS) Err() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.failed
}

// Close ends the stream and the socket.
func (t *TTS) Close() error {
	t.once.Do(func() { close(t.stop) })
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	// The documented end-of-stream is an empty text message; best effort,
	// since the socket is being closed either way.
	if t.dialogue {
		_ = t.writeRaw(ctx, dialogueOut{CloseSocket: true})
	} else {
		_ = t.write(ctx, outbound{Text: ""})
	}
	return t.conn.Close(websocket.StatusNormalClosure, "")
}

func (t *TTS) write(ctx context.Context, m outbound) error { return t.writeRaw(ctx, m) }

func (t *TTS) writeRaw(ctx context.Context, m any) error {
	msg, err := json.Marshal(m)
	if err != nil {
		return err
	}
	t.wmu.Lock()
	defer t.wmu.Unlock()
	wctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	if err := t.conn.Write(wctx, websocket.MessageText, msg); err != nil {
		return err
	}
	t.lastSend = time.Now()
	return nil
}

// keepalive holds the socket open through a silence longer than the server's
// idle limit. A lone space is buffered, never spoken.
func (t *TTS) keepalive(ctx context.Context) {
	every := keepaliveEvery
	if t.dialogue {
		every = dialogueKeepaliveEvery
	}
	tick := time.NewTicker(every / 2)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.stop:
			return
		case <-tick.C:
			t.wmu.Lock()
			idle := time.Since(t.lastSend)
			t.wmu.Unlock()
			if idle < every || t.Err() != "" {
				continue
			}
			var err error
			if t.dialogue {
				err = t.writeRaw(ctx, dialogueOut{KeepAlive: true})
			} else {
				err = t.write(ctx, outbound{Text: " "})
			}
			if err != nil {
				return
			}
		}
	}
}

func (t *TTS) read(ctx context.Context) {
	defer close(t.audio)
	defer t.once.Do(func() { close(t.stop) })
	for {
		_, data, err := t.conn.Read(ctx)
		if err != nil {
			if t.Err() == "" {
				if s := websocket.CloseStatus(err); s != -1 && s != websocket.StatusNormalClosure {
					t.fail(closeReason(err))
				}
			}
			return
		}
		pcm, final, problem := t.decode(data)
		if problem != "" {
			t.fail(problem)
			return
		}
		if len(pcm) > 0 {
			select {
			case t.audio <- pcm:
			case <-ctx.Done():
				return
			}
		}
		if final {
			return
		}
	}
}

// decode extracts audio from one message, keeping chunks sample-aligned: PCM
// split across messages on an odd byte would otherwise turn every following
// sample into noise.
func (t *TTS) decode(data []byte) (pcm []byte, final bool, problem string) {
	var m inbound
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, false, ""
	}
	if m.Error != "" || (m.Audio == "" && !m.IsFinal && m.Message != "") {
		reason := strings.TrimSpace(m.Error + " " + m.Message)
		return nil, false, reason
	}
	if m.Audio != "" {
		raw, err := base64.StdEncoding.DecodeString(m.Audio)
		if err == nil && len(raw) > 0 {
			t.mu.Lock()
			if len(t.carry) > 0 {
				raw = append(t.carry, raw...)
				t.carry = nil
			}
			if len(raw)%2 == 1 {
				t.carry = raw[len(raw)-1:]
				raw = raw[:len(raw)-1]
			}
			t.mu.Unlock()
			pcm = raw
		}
	}
	return pcm, m.IsFinal || m.IsFinalSnake, ""
}

func (t *TTS) fail(reason string) {
	t.mu.Lock()
	if t.failed == "" {
		t.failed = reason
	}
	t.mu.Unlock()
}

// closeReason keeps what ElevenLabs said when it closed, which is where a quota
// or a bad voice id is explained.
func closeReason(err error) string {
	var ce websocket.CloseError
	if errors.As(err, &ce) && ce.Reason != "" {
		return fmt.Sprintf("closed (%d): %s", ce.Code, ce.Reason)
	}
	return fmt.Sprintf("closed: %v", err)
}
