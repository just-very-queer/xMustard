// Package modelrelay is xMustard's streaming client for OpenAI-compatible
// chat-completions endpoints: one attempt per call, bounded buffers, typed failures.
//
// A stream that ends without its finish chunk is a failure, never an answer (harness
// design 4.4): a cut stream can look like a complete sentence or a complete tool call.
package modelrelay

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Bounds. No reference decides an SSE line cap (design 4.4), so these are xMustard's own.
const (
	// MaxLineBytes bounds one SSE line and one event. Chunks are a few hundred bytes;
	// 1 MiB leaves room for endpoints that send a whole tool call in one chunk.
	MaxLineBytes = 1 << 20
	// MaxResponseBytes bounds the text, reasoning and tool arguments of one response.
	MaxResponseBytes = 2 << 20
	// MaxStreamBytes bounds everything read from one response, with its framing.
	MaxStreamBytes = 64 << 20
	// MaxToolCalls bounds the calls of one response.
	MaxToolCalls = 64

	maxErrorBody    = 8 << 10
	maxErrorMessage = 512
)

const (
	defaultFirstEvent = 180 * time.Second // reasoning models can think for minutes first
	defaultIdle       = 120 * time.Second
	defaultTotal      = 20 * time.Minute
	// After the finish chunk only a usage chunk and [DONE] are owed. Some hosts hold the
	// connection open instead; oh-my-pi waits the same 2.5 s
	// (packages/ai/src/providers/openai-completions.ts:965).
	postFinishGrace = 2500 * time.Millisecond
	// After [DONE] the body's end lets the connection be reused; it is not worth a wait.
	postDoneGrace = 100 * time.Millisecond
)

// Config configures a Client.
type Config struct {
	BaseURL string // up to and including the version segment, e.g. https://host/v1
	APIKey  string // optional; sent as a bearer token and never reported
	// NoStreamUsage omits stream_options.include_usage, which some endpoints reject.
	NoStreamUsage bool
	// Timeouts; zero values take the defaults.
	FirstEvent, Idle, Total time.Duration
	// Transport replaces the default transport (tests).
	Transport http.RoundTripper
}

// Client calls one endpoint. It is safe for concurrent use.
type Client struct {
	cfg      Config
	endpoint string
	http     *http.Client
}

// New checks cfg and returns a client.
func New(cfg Config) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("model base URL must be an http or https URL") // not quoted: it may hold userinfo
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("model base URL must not hold credentials, a query or a fragment")
	}
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	for _, r := range cfg.APIKey {
		if r < 0x21 || r > 0x7e {
			return nil, errors.New("model API key holds a character that is not allowed in a header")
		}
	}
	if cfg.FirstEvent <= 0 {
		cfg.FirstEvent = defaultFirstEvent
	}
	if cfg.Idle <= 0 {
		cfg.Idle = defaultIdle
	}
	if cfg.Total <= 0 {
		cfg.Total = defaultTotal
	}
	tr := cfg.Transport
	if tr == nil {
		tr = &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout: 15 * time.Second,
			ForceAttemptHTTP2:   true,
			MaxIdleConns:        4,
			IdleConnTimeout:     90 * time.Second,
		}
	}
	return &Client{cfg: cfg, endpoint: u.String() + "/chat/completions", http: &http.Client{
		Transport: tr,
		// A redirect would resend the conversation to a host the operator did not name.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// Message is one conversation message.
type Message struct {
	Role       string
	Content    string
	ToolCalls  []ToolCall // assistant
	ToolCallID string     // tool
	// Reasoning and the field it arrived in go back with an assistant message that called
	// tools: DeepSeek and Kimi reject the next request without it (pi-mono carries the
	// same compat, packages/ai/src/api/openai-completions.ts:1303).
	Reasoning, ReasoningField string
}

// Size is the message's share of a transcript bound.
func (m Message) Size() int {
	n := len(m.Content) + len(m.Reasoning) + 64
	for _, c := range m.ToolCalls {
		n += len(c.Arguments) + len(c.Name) + len(c.ID) + 64
	}
	return n
}

// MarshalJSON writes the wire form. An assistant message with only tool calls sends a
// null content, as the API defines it.
func (m Message) MarshalJSON() ([]byte, error) {
	w := map[string]any{"role": m.Role, "content": m.Content}
	if m.ToolCallID != "" {
		w["tool_call_id"] = m.ToolCallID
	}
	if len(m.ToolCalls) > 0 {
		if m.Content == "" {
			w["content"] = nil
		}
		calls := make([]map[string]any, len(m.ToolCalls))
		for i, c := range m.ToolCalls {
			calls[i] = map[string]any{"id": c.ID, "type": "function",
				"function": map[string]string{"name": c.Name, "arguments": c.Arguments}}
		}
		w["tool_calls"] = calls
		if m.Reasoning != "" && m.ReasoningField != "" {
			w[m.ReasoningField] = m.Reasoning
		}
	}
	return marshal(w)
}

// Tool is one function offered to the model; Parameters is its JSON schema.
type Tool struct {
	Name        string
	Description string
	Parameters  json.RawMessage
}

// ToolCall is one assembled call. Arguments is the model's text, which may not be valid
// JSON; the caller decides what to do with it.
type ToolCall struct {
	ID        string
	Name      string
	Arguments string
}

// Request is one model call.
type Request struct {
	Model    string
	Messages []Message
	Tools    []Tool
}

// Usage counts tokens. Input includes the cached part.
type Usage struct {
	Input       int  `json:"input"`
	CachedInput int  `json:"cached_input"`
	Output      int  `json:"output"`
	Estimated   bool `json:"estimated"` // the endpoint reported none; counted as bytes/4
}

// Finish reasons a Response can carry.
const (
	FinishStop   = "stop"
	FinishTools  = "tool_calls"
	FinishLength = "length" // the output limit cut the answer; its tool calls are not usable
)

// Response is a finished answer. After a failure it still carries the usage estimate and
// the latencies, so every request gets its usage row.
type Response struct {
	Text                      string
	Reasoning, ReasoningField string
	ToolCalls                 []ToolCall
	Finish                    string
	Usage                     Usage
	FirstEvent                time.Duration // request start to first chunk; 0 when none came
	Total                     time.Duration
}

// EstimateTokens is the bytes/4 estimate used when an endpoint reports no usage.
func EstimateTokens(bytes int) int { return (bytes + 3) / 4 }

func marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // \u003c for every '<' in source code only costs tokens
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

func (c *Client) encode(req Request) ([]byte, error) {
	body := struct {
		Model         string           `json:"model"`
		Messages      []Message        `json:"messages"`
		Tools         []map[string]any `json:"tools,omitempty"`
		Stream        bool             `json:"stream"`
		StreamOptions map[string]bool  `json:"stream_options,omitempty"`
	}{Model: req.Model, Messages: req.Messages, Stream: true}
	if !c.cfg.NoStreamUsage {
		body.StreamOptions = map[string]bool{"include_usage": true}
	}
	for _, t := range req.Tools {
		body.Tools = append(body.Tools, map[string]any{"type": "function", "function": map[string]any{
			"name": t.Name, "description": t.Description, "parameters": t.Parameters}})
	}
	return marshal(body)
}

// EstimateInput is the input-token estimate of req, for admission before a call.
func (c *Client) EstimateInput(req Request) int {
	b, err := c.encode(req)
	if err != nil {
		return 0
	}
	return EstimateTokens(len(b))
}

var (
	errFirstEvent = errors.New("no event arrived in time")
	errIdle       = errors.New("the stream went silent")
	errTotal      = errors.New("the call took too long")
	errGrace      = errors.New("grace over")
)

// Stream makes one call. onText receives the answer's text as it arrives, in whole
// characters; an error from it stops the call and is returned. A failed call returns a
// *Failure; a cancelled ctx returns ctx.Err(). Both come with a non-nil Response.
func (c *Client) Stream(ctx context.Context, req Request, onText func(string) error) (*Response, error) {
	start := time.Now()
	a := &assembly{onText: onText}
	body, err := c.encode(req)
	if err != nil {
		return &Response{}, failf(InvalidRequest, "the request cannot be encoded: %v", err)
	}
	err = c.stream(ctx, body, a, start)
	res := a.response()
	if err != nil && a.done() && !a.emitFailed && ctx.Err() == nil {
		err = nil // the answer was complete before the connection misbehaved
	}
	if err == nil {
		err = a.show(len(a.text)) // a half character still waiting for its rest
	}
	if !a.sawUsage {
		res.Usage = Usage{Input: EstimateTokens(len(body)), Output: EstimateTokens(a.size), Estimated: true}
	}
	res.FirstEvent, res.Total = a.first, time.Since(start)
	var f *Failure
	if errors.As(err, &f) {
		f.Message = c.clean(f.Message)
		f.RetryAfter = c.clean(f.RetryAfter)
	}
	return res, err
}

// clean bounds endpoint text for an error message and removes the key from it: some
// endpoints and proxies echo the credential they rejected.
func (c *Client) clean(s string) string {
	if c.cfg.APIKey != "" {
		s = strings.ReplaceAll(s, c.cfg.APIKey, "[REDACTED]")
	}
	s = strings.ToValidUTF8(strings.Join(strings.Fields(s), " "), "")
	if len(s) > maxErrorMessage {
		s = strings.ToValidUTF8(s[:maxErrorMessage], "") + "..."
	}
	return s
}

func (c *Client) stream(parent context.Context, body []byte, a *assembly, start time.Time) error {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	total := time.AfterFunc(c.cfg.Total, func() { cancel(errTotal) })
	defer total.Stop()
	// One silence timer covers the header wait, the gaps between lines and the tail after
	// the finish chunk; its cause says which it was.
	w := &watchdog{cancel: cancel}
	defer w.stop()
	w.arm(c.cfg.FirstEvent, errFirstEvent)

	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return failf(InvalidRequest, "the request cannot be built")
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("Accept", "text/event-stream")
	if c.cfg.APIKey != "" {
		hr.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}
	resp, err := c.http.Do(hr)
	if err != nil {
		return transportFailure(parent, ctx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		e := parseAPIError(b)
		f := &Failure{Class: classify(resp.StatusCode, e), Status: resp.StatusCode, Message: e.Message}
		if resp.StatusCode == http.StatusUnauthorized {
			f.Message = "the endpoint rejected the credential" // its text often quotes part of the key
		} else if f.Message == "" {
			f.Message = http.StatusText(resp.StatusCode)
		}
		if ra := resp.Header.Get("Retry-After"); len(ra) <= 64 {
			f.RetryAfter = ra
		}
		return f
	}
	if ct := resp.Header.Get("Content-Type"); strings.HasPrefix(ct, "application/json") || strings.HasPrefix(ct, "text/html") {
		return failf(Protocol, "the endpoint answered %s, not an event stream", strings.SplitN(ct, ";", 2)[0])
	}

	var graceFor string // which grace runs; armed once each, so keep-alives cannot extend it
	lines := &lineReader{r: bufio.NewReaderSize(resp.Body, 32<<10)}
	var event []byte
	dispatch := func(atEOF bool) (stop bool, err error) {
		data := bytes.TrimSpace(event)
		if len(data) == 0 {
			return false, nil
		}
		if string(data) == "[DONE]" {
			a.sawDone = true
			event = event[:0]
			return false, nil
		}
		if a.first == 0 {
			a.first = time.Since(start)
		}
		if err := a.chunk(data, atEOF); err != nil {
			return true, err
		}
		event = event[:0]
		return a.closed, nil
	}
	for {
		line, err := lines.next()
		if errors.Is(err, io.EOF) {
			// a last event without its blank line still counts when it is whole
			if _, err := dispatch(true); err != nil {
				return err
			}
			return a.end()
		}
		if err != nil {
			var f *Failure
			if errors.As(err, &f) {
				return f
			}
			return transportFailure(parent, ctx, err)
		}
		if len(line) == 0 {
			if stop, err := dispatch(false); stop || err != nil {
				return err
			}
			switch {
			case a.sawDone && a.finish == "":
				return a.end()
			case a.sawDone && graceFor != "done":
				graceFor = "done"
				w.arm(postDoneGrace, errGrace)
			case a.done() && graceFor == "":
				graceFor = "finish"
				w.arm(postFinishGrace, errGrace)
			}
			continue
		}
		if !a.done() && a.first != 0 { // a comment before the first event is a queue keep-alive, not an event
			w.arm(c.cfg.Idle, errIdle)
		}
		if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			data = bytes.TrimPrefix(data, []byte(" "))
			if len(event) > 0 {
				event = append(event, '\n')
			}
			if len(event)+len(data) > MaxLineBytes {
				return failf(Protocol, "an event exceeds %d bytes", MaxLineBytes)
			}
			event = append(event, data...)
		}
	}
}

// watchdog cancels the call after a silence. arm replaces the running timer.
type watchdog struct {
	cancel context.CancelCauseFunc
	t      *time.Timer
}

func (w *watchdog) arm(d time.Duration, cause error) {
	w.stop()
	w.t = time.AfterFunc(d, func() { w.cancel(cause) })
}

func (w *watchdog) stop() {
	if w.t != nil {
		w.t.Stop()
	}
}

// transportFailure names a failed dial, write or read. The caller's own cancellation is
// not a failure of the call and stays a context error.
func transportFailure(parent, ctx context.Context, err error) error {
	if parent.Err() != nil {
		return parent.Err()
	}
	if cause := context.Cause(ctx); cause != nil {
		return failf(Timeout, "%v", cause)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return failf(Timeout, "connecting timed out")
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return failf(Network, "the connection was cut before the finish chunk")
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err // without the URL
	}
	return failf(Network, "%v", err)
}

// lineReader yields lines without their terminator and bounds each line and the total.
type lineReader struct {
	r     *bufio.Reader
	buf   []byte
	total int
}

func (l *lineReader) next() ([]byte, error) {
	l.buf = l.buf[:0]
	for {
		part, err := l.r.ReadSlice('\n')
		l.total += len(part)
		if len(l.buf)+len(part) > MaxLineBytes {
			return nil, failf(Protocol, "a stream line exceeds %d bytes", MaxLineBytes)
		}
		if l.total > MaxStreamBytes {
			return nil, failf(Protocol, "the stream exceeds %d bytes", MaxStreamBytes)
		}
		l.buf = append(l.buf, part...)
		switch {
		case err == nil:
			return bytes.TrimRight(l.buf, "\r\n"), nil
		case errors.Is(err, bufio.ErrBufferFull):
		case errors.Is(err, io.EOF) && len(l.buf) > 0:
			return bytes.TrimRight(l.buf, "\r\n"), nil // the next call reports the end
		default:
			return nil, err
		}
	}
}

// assembly builds a Response from chunks.
type assembly struct {
	onText     func(string) error
	emitFailed bool

	text, reasoning []byte
	shown           int // bytes of text already given to onText
	reasoningField  string
	calls           []*callState
	size            int
	finish          string
	sawDone, closed bool
	sawUsage        bool
	usage           Usage
	first           time.Duration
}

type callState struct {
	index    int
	hasIndex bool
	id, name string
	args     []byte
}

func (a *assembly) done() bool { return a.finish != "" }

type wireUsage struct {
	Prompt     int `json:"prompt_tokens"`
	Completion int `json:"completion_tokens"`
	Details    *struct {
		Cached int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	Cached   int `json:"cached_tokens"`           // Moonshot
	CacheHit int `json:"prompt_cache_hit_tokens"` // DeepSeek
}

type wireChunk struct {
	Choices []struct {
		Delta struct {
			Content          json.RawMessage `json:"content"`
			ReasoningContent json.RawMessage `json:"reasoning_content"`
			Reasoning        json.RawMessage `json:"reasoning"`
			ToolCalls        []struct {
				Index    *int   `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string     `json:"finish_reason"`
		Usage        *wireUsage `json:"usage"` // Moonshot reports it here
	} `json:"choices"`
	Usage *wireUsage      `json:"usage"`
	Error json.RawMessage `json:"error"`
}

func (a *assembly) chunk(data []byte, atEOF bool) error {
	var c wireChunk
	if err := json.Unmarshal(data, &c); err != nil {
		if atEOF {
			return failf(Protocol, "the stream was cut inside an event")
		}
		return failf(Protocol, "a stream event is not a chat-completions chunk")
	}
	if len(c.Error) > 0 && string(c.Error) != "null" {
		e := parseAPIError(data)
		var status int
		_, _ = fmt.Sscan(e.code(), &status)
		if status < 400 || status > 599 {
			status = 0
		}
		return &Failure{Class: classify(status, e), Status: status, Message: e.Message}
	}
	a.setUsage(c.Usage)
	if len(c.Choices) == 0 {
		// the usage-only chunk closes the stream; hosts that send neither [DONE] nor an end
		// after it are not waited for
		a.closed = a.done() && c.Usage != nil
		return nil
	}
	ch := c.Choices[0]
	if c.Usage == nil {
		a.setUsage(ch.Usage)
	}
	field, raw := "reasoning_content", ch.Delta.ReasoningContent
	if t, _ := decodeText(raw); len(t) == 0 {
		field, raw = "reasoning", ch.Delta.Reasoning
	}
	if t, err := decodeText(raw); err == nil && len(t) > 0 {
		if err := a.grow(len(t)); err != nil {
			return err
		}
		a.reasoning, a.reasoningField = append(a.reasoning, t...), field
	}
	t, err := decodeText(ch.Delta.Content)
	if err != nil {
		return failf(Protocol, "a content delta is not text")
	}
	if len(t) > 0 {
		if err := a.grow(len(t)); err != nil {
			return err
		}
		a.text = append(a.text, t...)
		if err := a.show(wholeText(a.text)); err != nil {
			return err
		}
	}
	for _, tc := range ch.Delta.ToolCalls {
		cs, err := a.call(tc.Index, tc.ID)
		if err != nil {
			return err
		}
		if cs.id == "" {
			cs.id = tc.ID
		}
		if cs.name == "" {
			cs.name = tc.Function.Name
		}
		args, err := decodeText(tc.Function.Arguments)
		if err != nil {
			args = tc.Function.Arguments // some endpoints send the object itself, not its text
		}
		if err := a.grow(len(args) + len(tc.ID) + len(tc.Function.Name)); err != nil {
			return err
		}
		cs.args = append(cs.args, args...)
	}
	if ch.FinishReason == "" {
		return nil
	}
	switch ch.FinishReason {
	case "stop", "end":
		a.finish = FinishStop
	case "tool_calls", "function_call":
		a.finish = FinishTools
	case "length":
		a.finish = FinishLength
	case "content_filter":
		return failf(ContentFilter, "the endpoint's content filter stopped the answer")
	case "network_error", "error":
		return failf(Provider, "the endpoint reported finish_reason %q", ch.FinishReason)
	default:
		return failf(Protocol, "unknown finish_reason %.40q", ch.FinishReason)
	}
	return nil
}

// call finds the call a delta belongs to: by index, else by id, else the latest one. A
// new id on a known index starts no new call, because some endpoints repeat or change the
// id on every delta.
func (a *assembly) call(index *int, id string) (*callState, error) {
	for _, cs := range a.calls {
		if index != nil && cs.hasIndex && cs.index == *index {
			return cs, nil
		}
		if index == nil && id != "" && cs.id == id {
			return cs, nil
		}
	}
	if index == nil && id == "" && len(a.calls) > 0 {
		return a.calls[len(a.calls)-1], nil
	}
	if len(a.calls) >= MaxToolCalls {
		return nil, failf(Protocol, "a response holds more than %d tool calls", MaxToolCalls)
	}
	cs := &callState{}
	if index != nil {
		cs.index, cs.hasIndex = *index, true
	}
	a.calls = append(a.calls, cs)
	return cs, nil
}

func (a *assembly) grow(n int) error {
	if a.size += n; a.size > MaxResponseBytes {
		return failf(Protocol, "a response exceeds %d bytes", MaxResponseBytes)
	}
	return nil
}

func (a *assembly) show(upTo int) error {
	if upTo <= a.shown {
		return nil
	}
	s := strings.ToValidUTF8(string(joinSurrogates(a.text[a.shown:upTo])), "\uFFFD")
	a.shown = upTo
	if a.onText == nil {
		return nil
	}
	if err := a.onText(s); err != nil {
		a.emitFailed = true
		return err
	}
	return nil
}

func (a *assembly) setUsage(u *wireUsage) {
	if u == nil || (u.Prompt == 0 && u.Completion == 0) {
		return
	}
	cached := max(u.Cached, u.CacheHit)
	if u.Details != nil {
		cached = max(cached, u.Details.Cached)
	}
	a.sawUsage = true
	a.usage = Usage{Input: u.Prompt, CachedInput: cached, Output: u.Completion}
}

func (a *assembly) end() error {
	if a.finish == "" {
		return failf(Protocol, "the stream ended without a finish chunk")
	}
	return nil
}

func (a *assembly) response() *Response {
	r := &Response{Finish: a.finish, Usage: a.usage, ReasoningField: a.reasoningField,
		Text:      strings.ToValidUTF8(string(joinSurrogates(a.text)), "\uFFFD"),
		Reasoning: strings.ToValidUTF8(string(joinSurrogates(a.reasoning)), "\uFFFD")}
	for i, cs := range a.calls {
		id := cs.id
		if id == "" {
			id = fmt.Sprintf("call_%d", i) // the tool result has to name something
		}
		r.ToolCalls = append(r.ToolCalls, ToolCall{ID: id, Name: cs.name, Arguments: string(joinSurrogates(cs.args))})
	}
	return r
}
