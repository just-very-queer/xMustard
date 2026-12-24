// Package openaifake is a scripted OpenAI-compatible chat-completions upstream on
// loopback port 0, for tests and the offline harness demo. It answers each request
// with the next scripted turn for the request's model and records what it was sent.
// It never contacts anything.
package openaifake

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	maxRequestBytes = 16 << 20
	// AnyModel keys the turns served to a model that has no entry of its own.
	AnyModel = "*"
)

// Script maps a model name to its turns, served in order. Keying by model keeps an
// orchestrator and a sister independent however their requests interleave.
type Script map[string][]Turn

// Turn is one scripted response.
type Turn struct {
	// Expect lists substrings the request body must contain (after JSON decoding of
	// message contents); a miss answers 400, so a script also proves that tool
	// results reached the model.
	Expect []string `json:"expect,omitempty"`

	// Status other than 0 or 200 answers Body with that status and no stream.
	Status  int               `json:"status,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    string            `json:"body,omitempty"`

	Events []Event `json:"events,omitempty"`
	// NoDone ends the body normally without the [DONE] sentinel.
	NoDone bool `json:"no_done,omitempty"`
	// Cut tears the connection down after Events, as a crashed upstream does.
	Cut bool `json:"cut,omitempty"`
	// Hold keeps the connection open and silent after Events until the client leaves.
	Hold bool `json:"hold,omitempty"`
	// WriteSize flushes the body every WriteSize bytes, so events and multi-byte
	// characters are split across network reads.
	WriteSize int `json:"write_size,omitempty"`
}

// Event is one or more stream chunks; set one kind per event.
type Event struct {
	DelayMS   int       `json:"delay_ms,omitempty"` // before the event
	Text      string    `json:"text,omitempty"`
	Reasoning string    `json:"reasoning,omitempty"` // sent as reasoning_content
	ToolCall  *ToolCall `json:"tool_call,omitempty"`
	Finish    string    `json:"finish,omitempty"`
	Usage     *Usage    `json:"usage,omitempty"` // a chunk with usage and no choices
	Raw       string    `json:"raw,omitempty"`   // written verbatim
}

// ToolCall streams one call: a first delta with id and name, then its arguments.
type ToolCall struct {
	Index int    `json:"index"`
	ID    string `json:"id"`
	Name  string `json:"name"`
	// Args is a JSON object, for script files; Arguments is the literal argument
	// string and wins when set.
	Args      json.RawMessage `json:"args,omitempty"`
	Arguments string          `json:"arguments,omitempty"`
	// SplitBytes cuts the arguments every SplitBytes bytes, also inside a multi-byte
	// character (the halves are then sent as raw bytes). 0 sends them whole.
	SplitBytes int `json:"split_bytes,omitempty"`
}

// Usage is the usage block of a chunk.
type Usage struct {
	Prompt     int `json:"prompt"`
	Cached     int `json:"cached,omitempty"`
	Completion int `json:"completion"`
}

// Request is one recorded request.
type Request struct {
	Model         string
	Authorization string
	Body          []byte
}

// Message is the part of a recorded message tests assert on.
type Message struct {
	Role       string `json:"role"`
	Content    string `json:"content"`
	ToolCallID string `json:"tool_call_id"`
	Reasoning  string `json:"reasoning_content"`
	ToolCalls  []struct {
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

// Messages decodes the request's messages.
func (r Request) Messages() []Message {
	var b struct {
		Messages []Message `json:"messages"`
	}
	_ = json.Unmarshal(r.Body, &b)
	return b.Messages
}

// ToolNames lists the functions the request offered, in order.
func (r Request) ToolNames() []string {
	var b struct {
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	_ = json.Unmarshal(r.Body, &b)
	var out []string
	for _, t := range b.Tools {
		out = append(out, t.Function.Name)
	}
	return out
}

// Server is a running fake.
type Server struct {
	// OnRequest, when set before the first request, is called for each one.
	OnRequest func(Request)
	// Gone receives one value per held connection its client closed.
	Gone chan struct{}

	srv  *http.Server
	ln   net.Listener
	quit chan struct{}
	once sync.Once

	mu       sync.Mutex
	script   Script
	requests []Request
}

// Start serves script on a random loopback port.
func Start(script Script) (*Server, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &Server{ln: ln, quit: make(chan struct{}), Gone: make(chan struct{}, 64), script: Script{}}
	for m, turns := range script {
		s.script[m] = append([]Turn(nil), turns...)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.chat)
	s.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = s.srv.Serve(ln) }()
	return s, nil
}

// BaseURL is the endpoint base, ending in /v1.
func (s *Server) BaseURL() string { return "http://" + s.ln.Addr().String() + "/v1" }

// Close stops the server and releases held connections.
func (s *Server) Close() {
	s.once.Do(func() {
		close(s.quit)
		_ = s.srv.Close()
	})
}

// Requests returns the requests received so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

// Remaining counts the scripted turns not yet served.
func (s *Server) Remaining() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, turns := range s.script {
		n += len(turns)
	}
	return n
}

func (s *Server) next(model string) (Turn, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := model
	if _, ok := s.script[key]; !ok {
		key = AnyModel
	}
	turns := s.script[key]
	if len(turns) == 0 {
		return Turn{}, false
	}
	s.script[key] = turns[1:]
	return turns[0], true
}

func (s *Server) chat(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	var head struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if err != nil || json.Unmarshal(body, &head) != nil {
		writeError(w, 400, "unreadable request body")
		return
	}
	req := Request{Model: head.Model, Authorization: r.Header.Get("Authorization"), Body: body}
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.mu.Unlock()
	if s.OnRequest != nil {
		s.OnRequest(req)
	}
	if !head.Stream {
		writeError(w, 400, "this fake only streams")
		return
	}
	turn, ok := s.next(head.Model)
	if !ok {
		writeError(w, 500, "openaifake: no scripted turn left for model "+head.Model)
		return
	}
	if miss := unmet(turn.Expect, req); miss != "" {
		writeError(w, 400, fmt.Sprintf("openaifake: the request does not contain %q", miss))
		return
	}
	for k, v := range turn.Headers {
		w.Header().Set(k, v)
	}
	if turn.Status != 0 && turn.Status != 200 {
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(turn.Status)
		_, _ = io.WriteString(w, turn.Body)
		return
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "text/event-stream")
	}
	w.WriteHeader(200)
	s.stream(w, r, head.Model, turn)
}

func (s *Server) stream(w http.ResponseWriter, r *http.Request, model string, turn Turn) {
	f, _ := w.(http.Flusher)
	send := func(b []byte) bool {
		size := turn.WriteSize
		if size <= 0 {
			size = max(len(b), 1)
		}
		for len(b) > 0 {
			n := min(size, len(b))
			if _, err := w.Write(b[:n]); err != nil {
				return false
			}
			if f != nil {
				f.Flush()
			}
			b = b[n:]
		}
		return true
	}
	if f != nil {
		f.Flush() // headers reach the client even when the first event is delayed or held
	}
	for _, ev := range turn.Events {
		if ev.DelayMS > 0 {
			select {
			case <-time.After(time.Duration(ev.DelayMS) * time.Millisecond):
			case <-r.Context().Done():
				return
			case <-s.quit:
				return
			}
		}
		for _, chunk := range ev.chunks(model) {
			if !send(chunk) {
				return
			}
		}
	}
	switch {
	case turn.Hold:
		select {
		case <-r.Context().Done():
			select {
			case s.Gone <- struct{}{}:
			default:
			}
		case <-s.quit:
		}
	case turn.Cut:
		panic(http.ErrAbortHandler) // net/http closes the connection without ending the body
	case !turn.NoDone:
		send([]byte("data: [DONE]\n\n"))
	}
}

func unmet(expect []string, req Request) string {
	if len(expect) == 0 {
		return ""
	}
	var all strings.Builder
	for _, m := range req.Messages() {
		all.WriteString(m.Content)
		all.WriteByte('\n')
	}
	for _, e := range expect {
		if !strings.Contains(all.String(), e) {
			return e
		}
	}
	return ""
}

func (e Event) chunks(model string) [][]byte {
	var out [][]byte
	if e.Text != "" {
		out = append(out, choice(model, `{"content":`+quote(e.Text)+`}`, ""))
	}
	if e.Reasoning != "" {
		out = append(out, choice(model, `{"reasoning_content":`+quote(e.Reasoning)+`}`, ""))
	}
	if tc := e.ToolCall; tc != nil {
		args := tc.Arguments
		if args == "" && len(tc.Args) > 0 {
			var b bytes.Buffer
			if json.Compact(&b, tc.Args) == nil {
				args = b.String()
			}
		}
		out = append(out, choice(model, fmt.Sprintf(
			`{"tool_calls":[{"index":%d,"id":%s,"type":"function","function":{"name":%s,"arguments":""}}]}`,
			tc.Index, quote(tc.ID), quote(tc.Name)), ""))
		size := tc.SplitBytes
		if size <= 0 {
			size = max(len(args), 1)
		}
		for len(args) > 0 {
			n := min(size, len(args))
			out = append(out, choice(model, fmt.Sprintf(
				`{"tool_calls":[{"index":%d,"function":{"arguments":%s}}]}`, tc.Index, quote(args[:n])), ""))
			args = args[n:]
		}
	}
	if e.Finish != "" {
		out = append(out, choice(model, `{}`, e.Finish))
	}
	if u := e.Usage; u != nil {
		out = append(out, []byte(fmt.Sprintf(
			"data: {\"id\":\"fake\",\"object\":\"chat.completion.chunk\",\"model\":%s,\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d,\"total_tokens\":%d,\"prompt_tokens_details\":{\"cached_tokens\":%d}}}\n\n",
			quote(model), u.Prompt, u.Completion, u.Prompt+u.Completion, u.Cached)))
	}
	if e.Raw != "" {
		out = append(out, []byte(e.Raw))
	}
	return out
}

func choice(model, delta, finish string) []byte {
	fr := "null"
	if finish != "" {
		fr = quote(finish)
	}
	return []byte(`data: {"id":"fake","object":"chat.completion.chunk","model":` + quote(model) +
		`,"choices":[{"index":0,"delta":` + delta + `,"finish_reason":` + fr + "}]}\n\n")
}

// quote writes a JSON string and passes bytes above 0x7f through unchanged, unlike
// json.Marshal, which would replace half of a character with U+FFFD and so hide the
// split a script asked for.
func quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c < 0x20:
			fmt.Fprintf(&b, `\u%04x`, c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": msg}})
}

// ParseScript reads a JSON script and refuses unknown fields, so a misspelled one
// cannot silently weaken an expectation.
func ParseScript(r io.Reader) (Script, error) {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	var s Script
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("openaifake script: %w", err)
	}
	if len(s) == 0 {
		return nil, errors.New("openaifake script: no models")
	}
	return s, nil
}
