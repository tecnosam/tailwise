// Package otlp receives OTLP traces and turns them into trace records, reading
// spans by the OpenInference conventions Phoenix and its instrumentors use.
package otlp

import (
	"cmp"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/tecnosam/tailwise/internal/trace"
)

const (
	attrSpanKind       = "openinference.span.kind"
	attrInputValue     = "input.value"
	attrOutputValue    = "output.value"
	attrToolName       = "tool.name"
	attrToolParameters = "tool.parameters"
	attrProjectName    = "openinference.project.name"

	kindAgent     = "AGENT"
	kindChain     = "CHAIN"
	kindLLM       = "LLM"
	kindTool      = "TOOL"
	kindRetriever = "RETRIEVER"

	retrievalDocFmt = "retrieval.documents.%d.document.content"

	// An LLM span's prompt, one message per index; a message's text is in
	// content, or split over contents parts.
	inputMessageRoleFmt    = "llm.input_messages.%d.message.role"
	inputMessageContentFmt = "llm.input_messages.%d.message.content"
	inputMessagePartFmt    = "llm.input_messages.%d.message.contents.%d.message_content.text"
	outputMessageRole      = "llm.output_messages.0.message.role"
	outputMessageContent   = "llm.output_messages.0.message.content"
)

// Attributes an agent can set to say exactly what the model should see,
// instead of having it inferred from tool output.
const (
	AttrEvidenceFmt  = "tailwise.evidence.%d"
	AttrToolStatus   = "tailwise.tool.status"
	AttrSystemPrompt = "tailwise.system_prompt"
)

// ErrNotScorable means there is no root span with a question and an answer.
var ErrNotScorable = errors.New("trace is not scorable")

// Split groups spans by trace ID, one serialized TracesData each, skipping and
// counting spans without valid IDs.
func Split(batch []*tracepb.ResourceSpans) (byTrace map[string][]byte, skipped int, err error) {
	grouped := map[string]*tracepb.TracesData{}
	for _, rs := range batch {
		for _, ss := range rs.GetScopeSpans() {
			perTrace := map[string]*tracepb.ScopeSpans{}
			for _, span := range ss.GetSpans() {
				if !validID(span.GetTraceId(), 16) || !validID(span.GetSpanId(), 8) {
					skipped++
					continue
				}
				id := hex.EncodeToString(span.GetTraceId())
				out, ok := perTrace[id]
				if !ok {
					out = &tracepb.ScopeSpans{Scope: ss.GetScope(), SchemaUrl: ss.GetSchemaUrl()}
					perTrace[id] = out
					td := grouped[id]
					if td == nil {
						td = &tracepb.TracesData{}
						grouped[id] = td
					}
					td.ResourceSpans = append(td.ResourceSpans, &tracepb.ResourceSpans{
						Resource:   rs.GetResource(),
						SchemaUrl:  rs.GetSchemaUrl(),
						ScopeSpans: []*tracepb.ScopeSpans{out},
					})
				}
				out.Spans = append(out.Spans, span)
			}
		}
	}

	byTrace = make(map[string][]byte, len(grouped))
	for id, td := range grouped {
		data, err := proto.Marshal(td)
		if err != nil {
			return nil, skipped, fmt.Errorf("otlp: encode spans of trace %s: %w", id, err)
		}
		byTrace[id] = data
	}
	return byTrace, skipped, nil
}

// OTLP reserves an all-zero ID for "no ID".
func validID(id []byte, size int) bool {
	return len(id) == size && slices.ContainsFunc(id, func(b byte) bool { return b != 0 })
}

type Assembler struct {
	AgentAttributes []string
}

// Assemble ignores the agent: the trace goes to the default model.
func Assemble(traceID string, payloads [][]byte) (trace.Trace, error) {
	return Assembler{}.Assemble(traceID, payloads)
}

// Assemble merges a trace's span batches into the record the model scores,
// carrying the spans in its OTLP field. An empty output.value still scores:
// the agent ran and gave up. So does an AGENT root with no output.value at
// all, as an empty answer: the run crashed or ran out of steps, which is a
// failure worth review. Any other root needs one, which keeps ordinary
// service spans out.
func (a Assembler) Assemble(traceID string, payloads [][]byte) (trace.Trace, error) {
	merged, spans, err := merge(payloads)
	if err != nil {
		return trace.Trace{}, err
	}
	root := findRoot(spans)
	if root == nil {
		return trace.Trace{}, fmt.Errorf("%w: no spans", ErrNotScorable)
	}
	question := messageText(attr(root, attrInputValue), questionKeys)
	if strings.TrimSpace(question) == "" {
		return trace.Trace{}, fmt.Errorf("%w: root span %q has no %s", ErrNotScorable, root.GetName(), attrInputValue)
	}
	output, answered := lookup(root, attrOutputValue)
	if !answered && attr(root, attrSpanKind) != kindAgent {
		return trace.Trace{}, fmt.Errorf("%w: root span %q has no %s", ErrNotScorable, root.GetName(), attrOutputValue)
	}
	answer := messageText(output, answerKeys)
	if strings.TrimSpace(answer) == "" {
		answer = ""
	}

	calls := toolCallsOf(root, spans)
	t := trace.Trace{
		TraceID:      traceID,
		Agent:        a.agentOf(root, resourceOf(merged, root)),
		SystemPrompt: systemPrompt(root, spans),
		Question:     question,
		FinalAnswer:  answer,
		ToolCalls:    calls,
		Evidence:     evidence(root, spans, calls),
		Conversation: conversation(spans),
	}
	if t.OTLP, err = proto.Marshal(merged); err != nil {
		return trace.Trace{}, fmt.Errorf("otlp: encode trace %s: %w", traceID, err)
	}
	return t, nil
}

func (a Assembler) agentOf(root *tracepb.Span, res *resourcepb.Resource) trace.AgentName {
	for _, key := range a.AgentAttributes {
		if v := attr(root, key); v != "" {
			return agentName(v)
		}
		for _, kv := range res.GetAttributes() {
			if kv.GetKey() == key && anyString(kv.GetValue()) != "" {
				return agentName(anyString(kv.GetValue()))
			}
		}
	}
	return ""
}

func agentName(v string) trace.AgentName {
	if len(v) > trace.MaxAgentLength {
		v = strings.ToValidUTF8(v[:trace.MaxAgentLength], "")
	}
	return trace.AgentName(v)
}

func resourceOf(td *tracepb.TracesData, span *tracepb.Span) *resourcepb.Resource {
	for _, rs := range td.GetResourceSpans() {
		for _, ss := range rs.GetScopeSpans() {
			for _, s := range ss.GetSpans() {
				if s == span {
					return rs.GetResource()
				}
			}
		}
	}
	return nil
}

// merge drops spans seen twice: an exporter retrying a batch resends them.
func merge(payloads [][]byte) (*tracepb.TracesData, []*tracepb.Span, error) {
	merged := &tracepb.TracesData{}
	var spans []*tracepb.Span
	seen := map[string]bool{}
	for _, payload := range payloads {
		var td tracepb.TracesData
		if err := proto.Unmarshal(payload, &td); err != nil {
			return nil, nil, fmt.Errorf("otlp: decode stored spans: %w", err)
		}
		for _, rs := range td.GetResourceSpans() {
			for _, ss := range rs.GetScopeSpans() {
				kept := ss.Spans[:0]
				for _, span := range ss.GetSpans() {
					if id := string(span.GetSpanId()); !seen[id] {
						seen[id] = true
						kept = append(kept, span)
					}
				}
				ss.Spans = kept
				spans = append(spans, kept...)
			}
			merged.ResourceSpans = append(merged.ResourceSpans, rs)
		}
	}
	return merged, spans, nil
}

// findRoot picks a span whose parent is absent, preferring AGENT, then CHAIN,
// then the earliest.
func findRoot(spans []*tracepb.Span) *tracepb.Span {
	ids := make(map[string]bool, len(spans))
	for _, s := range spans {
		ids[string(s.GetSpanId())] = true
	}
	rank := func(s *tracepb.Span) int {
		switch attr(s, attrSpanKind) {
		case kindAgent:
			return 0
		case kindChain:
			return 1
		}
		return 2
	}
	var root *tracepb.Span
	for _, s := range spans {
		if len(s.GetParentSpanId()) != 0 && ids[string(s.GetParentSpanId())] {
			continue
		}
		if root == nil || rank(s) < rank(root) ||
			(rank(s) == rank(root) && s.GetStartTimeUnixNano() < root.GetStartTimeUnixNano()) {
			root = s
		}
	}
	return root
}

func spansOfKind(spans []*tracepb.Span, kind string) []*tracepb.Span {
	var out []*tracepb.Span
	for _, s := range spans {
		if attr(s, attrSpanKind) == kind {
			out = append(out, s)
		}
	}
	slices.SortStableFunc(out, func(a, b *tracepb.Span) int {
		return cmp.Compare(a.GetStartTimeUnixNano(), b.GetStartTimeUnixNano())
	})
	return out
}

func toolCall(s *tracepb.Span) trace.ToolCall {
	name := attr(s, attrToolName)
	if name == "" {
		name = s.GetName()
	}
	call := trace.ToolCall{Name: name, Args: toolArgs(s), Output: messageText(attr(s, attrOutputValue), outputKeys)}
	call.Status, _ = json.Marshal(toolStatus(s))
	return call
}

// toolArgs is the span's input if it is JSON, else its declared parameters,
// else the input as a JSON string.
func toolArgs(s *tracepb.Span) json.RawMessage {
	input := attr(s, attrInputValue)
	for _, candidate := range []string{input, attr(s, attrToolParameters)} {
		if candidate != "" && json.Valid([]byte(candidate)) {
			return json.RawMessage(candidate)
		}
	}
	if input == "" {
		return nil
	}
	quoted, _ := json.Marshal(input)
	return quoted
}

func toolStatus(s *tracepb.Span) string {
	if status, ok := lookup(s, AttrToolStatus); ok {
		return status
	}
	if s.GetStatus().GetCode() == tracepb.Status_STATUS_CODE_ERROR {
		return "error"
	}
	// Many tools report a failure as their output and leave the span OK.
	if reportsFailure(messageText(attr(s, attrOutputValue), outputKeys)) {
		return "error"
	}
	return "ok"
}

// reportsFailure is an output that starts "Error:", in any case.
func reportsFailure(output string) bool {
	head := strings.TrimSpace(output)
	return len(head) >= len("error:") && strings.EqualFold(head[:len("error:")], "error:")
}

// systemPrompt is tailwise.system_prompt on the root if the agent set it, else
// the system message of the first LLM call that has one: the agent's own
// instructions, as its instrumentor recorded them.
func systemPrompt(root *tracepb.Span, spans []*tracepb.Span) string {
	if explicit, ok := lookup(root, AttrSystemPrompt); ok {
		return explicit
	}
	for _, s := range spansOfKind(spans, kindLLM) {
		for i := 0; ; i++ {
			role, ok := lookup(s, fmt.Sprintf(inputMessageRoleFmt, i))
			if !ok {
				break
			}
			if role == "system" {
				if text := messageContent(s, i); strings.TrimSpace(text) != "" {
					return text
				}
			}
		}
	}
	return ""
}

// conversation is the user's and assistant's turns as the latest LLM call saw
// them: the call with the longest history, its input messages and its reply.
// System and tool messages are left out, and so are empty turns.
func conversation(spans []*tracepb.Span) []trace.Message {
	var last *tracepb.Span
	most := 0
	for _, s := range spansOfKind(spans, kindLLM) {
		n := 0
		for ; ; n++ {
			if _, ok := lookup(s, fmt.Sprintf(inputMessageRoleFmt, n)); !ok {
				break
			}
		}
		if n > 0 && n >= most {
			last, most = s, n
		}
	}
	if last == nil {
		return nil
	}
	var out []trace.Message
	add := func(role, content string) {
		if (role == "user" || role == "assistant") && strings.TrimSpace(content) != "" {
			out = append(out, trace.Message{Role: role, Content: content})
		}
	}
	for i := range most {
		add(attr(last, fmt.Sprintf(inputMessageRoleFmt, i)), messageContent(last, i))
	}
	add(cmp.Or(attr(last, outputMessageRole), "assistant"), attr(last, outputMessageContent))
	return out
}

func messageContent(s *tracepb.Span, i int) string {
	if content, ok := lookup(s, fmt.Sprintf(inputMessageContentFmt, i)); ok {
		return content
	}
	var parts []string
	for j := 0; ; j++ {
		text, ok := lookup(s, fmt.Sprintf(inputMessagePartFmt, i, j))
		if !ok {
			break
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, "\n")
}

// evidence comes from the most explicit source available: evidence attributes
// on the root, then RETRIEVER documents, then paragraphs of successful tool
// outputs.
func evidence(root *tracepb.Span, spans []*tracepb.Span, calls []trace.ToolCall) []string {
	if explicit := indexed(root, AttrEvidenceFmt); len(explicit) > 0 {
		return explicit
	}
	var out []string
	seen := map[string]bool{}
	add := func(text string) {
		if text = strings.TrimSpace(text); text != "" && !seen[text] {
			seen[text] = true
			out = append(out, text)
		}
	}
	for _, s := range spansOfKind(spans, kindRetriever) {
		for _, doc := range indexed(s, retrievalDocFmt) {
			add(doc)
		}
	}
	if len(out) > 0 {
		return out
	}
	for _, c := range calls {
		if c.StatusText() != "ok" {
			continue
		}
		for _, paragraph := range strings.Split(c.Output, "\n\n") {
			add(paragraph)
		}
	}
	return out
}

func indexed(s *tracepb.Span, format string) []string {
	var out []string
	for i := 0; ; i++ {
		v, ok := lookup(s, fmt.Sprintf(format, i))
		if !ok {
			return out
		}
		out = append(out, v)
	}
}

var (
	questionKeys = []string{"question", "input", "query", "prompt", "task", "text", "content"}
	answerKeys   = []string{"final_answer", "answer", "output", "result", "response", "text", "content"}
	outputKeys   = []string{"result", "output", "content", "text"}
)

// messageText unwraps an input or output value: a JSON string is unquoted; a
// JSON object gives the first of keys holding a string (looking inside a
// "response" object), or its message parts' text. Anything else is returned
// unchanged.
func messageText(value string, keys []string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	switch trimmed[0] {
	case '"':
		var s string
		if json.Unmarshal([]byte(trimmed), &s) == nil {
			return s
		}
	case '{':
		var obj map[string]json.RawMessage
		if json.Unmarshal([]byte(trimmed), &obj) != nil {
			return value
		}
		if inner, ok := obj["response"]; ok {
			var nested map[string]json.RawMessage
			if json.Unmarshal(inner, &nested) == nil {
				obj = nested
			}
		}
		for _, key := range keys {
			var s string
			if raw, ok := obj[key]; ok && json.Unmarshal(raw, &s) == nil {
				return s
			}
		}
		if text, ok := partsText(obj); ok {
			return text
		}
	}
	return value
}

// Where a Google ADK run keeps its messages: the user's under "new_message",
// the model's final one under "content".
var messageKeys = []string{"new_message", "content"}

// partsText joins the text of a {"parts": [{"text": ...}]} message, skipping
// thoughts and parts without text.
func partsText(obj map[string]json.RawMessage) (string, bool) {
	for _, key := range messageKeys {
		var message struct {
			Parts []struct {
				Text    string `json:"text"`
				Thought bool   `json:"thought"`
			} `json:"parts"`
		}
		raw, ok := obj[key]
		if !ok || json.Unmarshal(raw, &message) != nil || message.Parts == nil {
			continue
		}
		var b strings.Builder
		for _, part := range message.Parts {
			if !part.Thought {
				b.WriteString(part.Text)
			}
		}
		return b.String(), true
	}
	return "", false
}

func attr(s *tracepb.Span, key string) string {
	v, _ := lookup(s, key)
	return v
}

func lookup(s *tracepb.Span, key string) (string, bool) {
	for _, kv := range s.GetAttributes() {
		if kv.GetKey() == key {
			return anyString(kv.GetValue()), true
		}
	}
	return "", false
}

func anyString(v *commonpb.AnyValue) string {
	switch x := v.GetValue().(type) {
	case *commonpb.AnyValue_StringValue:
		return x.StringValue
	case *commonpb.AnyValue_BoolValue:
		return strconv.FormatBool(x.BoolValue)
	case *commonpb.AnyValue_IntValue:
		return strconv.FormatInt(x.IntValue, 10)
	case *commonpb.AnyValue_DoubleValue:
		return strconv.FormatFloat(x.DoubleValue, 'g', -1, 64)
	}
	return ""
}

type Annotation struct {
	Resource []*commonpb.KeyValue // set on every resource, e.g. a Phoenix project
	Root     []*commonpb.KeyValue // set on the root span, e.g. the eval.* decision
}

func Annotate(stored []byte, a Annotation) ([]*tracepb.ResourceSpans, error) {
	var td tracepb.TracesData
	if err := proto.Unmarshal(stored, &td); err != nil {
		return nil, fmt.Errorf("otlp: decode stored spans: %w", err)
	}
	return AnnotateSpans(td.GetResourceSpans(), a)
}

func AnnotateSpans(resourceSpans []*tracepb.ResourceSpans, a Annotation) ([]*tracepb.ResourceSpans, error) {
	var spans []*tracepb.Span
	for _, rs := range resourceSpans {
		if rs.Resource == nil {
			rs.Resource = &resourcepb.Resource{}
		}
		for _, kv := range a.Resource {
			rs.Resource.Attributes = SetAttr(rs.Resource.Attributes, kv)
		}
		for _, ss := range rs.GetScopeSpans() {
			spans = append(spans, ss.GetSpans()...)
		}
	}
	root := findRoot(spans)
	if root == nil {
		return nil, fmt.Errorf("%w: no spans", ErrNotScorable)
	}
	for _, kv := range a.Root {
		root.Attributes = SetAttr(root.Attributes, kv)
	}
	return resourceSpans, nil
}

func SetAttr(attrs []*commonpb.KeyValue, kv *commonpb.KeyValue) []*commonpb.KeyValue {
	for i, existing := range attrs {
		if existing.GetKey() == kv.GetKey() {
			attrs[i] = kv
			return attrs
		}
	}
	return append(attrs, kv)
}

func StringAttr(key, value string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: value}}}
}

func FloatAttr(key string, value float64) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: value}}}
}

func BoolAttr(key string, value bool) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: value}}}
}

func IntAttr(key string, value int64) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: value}}}
}
