package toolsclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestList_OK(t *testing.T) {
	mod := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.Method, http.MethodGet; got != want {
			t.Errorf("method = %q, want %q", got, want)
		}
		if got, want := r.URL.Path, "/tools/v1/tools/"; got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
		if got, want := r.URL.Query().Get("since_version"), "v42"; got != want {
			t.Errorf("since_version = %q, want %q", got, want)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer tok-1" {
			t.Errorf("Authorization = %q", got)
		}
		token := "next-cursor"
		_ = json.NewEncoder(w).Encode(ListResponse{
			Data: []ToolEntry{{
				ToolID:        "echo",
				Name:          "Echo",
				Descriptions:  map[string]string{"en": "Echoes input"},
				InputSchema:   map[string]any{"type": "object"},
				Tags:          []string{"demo"},
				Cost:          1,
				SourceVersion: "v42",
				ModifiedAt:    mod,
			}},
			NextPageToken: &token,
		})
	}))
	defer srv.Close()

	c := New(srv.URL + "/tools/v1")
	got, err := c.List(context.Background(), "tok-1", "v42")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got.Data) != 1 || got.Data[0].ToolID != "echo" {
		t.Fatalf("unexpected data: %+v", got)
	}
	if got.NextPageToken == nil || *got.NextPageToken != "next-cursor" {
		t.Fatalf("NextPageToken: %v", got.NextPageToken)
	}
	if !got.Data[0].ModifiedAt.Equal(mod) {
		t.Errorf("ModifiedAt = %v, want %v", got.Data[0].ModifiedAt, mod)
	}
}

func TestList_FirstSyncOmitsSinceVersion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			t.Errorf("expected no query, got %q", r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`{"data":[],"next_page_token":null}`))
	}))
	defer srv.Close()

	c := New(srv.URL)
	if _, err := c.List(context.Background(), "tok", ""); err != nil {
		t.Fatalf("List: %v", err)
	}
}

func TestGet_OK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.URL.Path, "/tools/echo/"; got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
		_, _ = w.Write([]byte(`{"tool_id":"echo","name":"Echo"}`))
	}))
	defer srv.Close()

	c := New(srv.URL)
	got, err := c.Get(context.Background(), "tok", "echo")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.ToolID != "echo" {
		t.Errorf("ToolID = %q", got.ToolID)
	}
}

func TestGet_Actions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"tool_id":"cat","actions":[{"path":"/config/workflows/{id}","actions":["config:getWorkflow"],"resource":"crn:aic:*:config::workflow:{id}"},{"path":"/files/{id}","actions":["file:getFile"],"resource":"crn:aic:*:file::file:**","conditions":{"StringEquals":{"file:id":["{id}"]}}}]}`))
	}))
	defer srv.Close()

	got, err := New(srv.URL).Get(context.Background(), "tok", "cat")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	want := []ToolAction{
		{Path: "/config/workflows/{id}", Actions: []string{"config:getWorkflow"}, Resource: "crn:aic:*:config::workflow:{id}"},
		{
			Path: "/files/{id}", Actions: []string{"file:getFile"}, Resource: "crn:aic:*:file::file:**",
			Conditions: map[string]map[string][]string{"StringEquals": {"file:id": {"{id}"}}},
		},
	}
	if !reflect.DeepEqual(got.Actions, want) {
		t.Errorf("Actions = %+v, want %+v", got.Actions, want)
	}
}

func TestGet_NotFoundReturnsTypedError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"class":"not_found","message":"no such tool"}`))
	}))
	defer srv.Close()

	c := New(srv.URL)
	_, err := c.Get(context.Background(), "tok", "missing")
	if err == nil {
		t.Fatal("expected error")
	}
	var te *Error
	if !errors.As(err, &te) {
		t.Fatalf("err type = %T", err)
	}
	if te.Class != ErrorClassNotFound {
		t.Errorf("Class = %q", te.Class)
	}
	if te.HTTPStatus != http.StatusNotFound {
		t.Errorf("HTTPStatus = %d", te.HTTPStatus)
	}
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("errors.Is(err, ErrNotFound) = false")
	}
}

func TestGet_EmptyToolIDIsClientValidation(t *testing.T) {
	c := New("http://unused")
	_, err := c.Get(context.Background(), "tok", "")
	if !errors.Is(err, ErrValidation) {
		t.Fatalf("want validation, got %v", err)
	}
}

func TestInvoke_OK(t *testing.T) {
	now := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %q", r.Method)
		}
		if r.URL.Path != "/tools/echo/invoke/" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got, want := r.Header.Get("Accept"), "application/json"; got != want {
			t.Errorf("Accept = %q, want %q", got, want)
		}
		var req InvokeRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode req: %v", err)
		}
		if req.ToolUseID != "tu-1" {
			t.Errorf("tool_use_id = %q", req.ToolUseID)
		}
		_ = json.NewEncoder(w).Encode(InvokeResult{
			ToolUseID:   req.ToolUseID,
			Output:      "ok",
			TokensOut:   1,
			StartedAt:   now,
			CompletedAt: now.Add(time.Second),
		})
	}))
	defer srv.Close()

	c := New(srv.URL)
	res, err := c.Invoke(context.Background(), "tok", "echo", InvokeRequest{
		ToolUseID: "tu-1",
		Input:     map[string]any{"x": 1},
		TimeoutMS: 5000,
	})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if res.Output != "ok" || res.ToolUseID != "tu-1" {
		t.Errorf("res = %+v", res)
	}
}

func TestInvoke_ValidationFromServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"class":"validation","message":"bad input"}`))
	}))
	defer srv.Close()

	c := New(srv.URL)
	_, err := c.Invoke(context.Background(), "tok", "echo", InvokeRequest{
		ToolUseID: "tu-1",
	})
	if !errors.Is(err, ErrValidation) {
		t.Fatalf("want validation, got %v", err)
	}
}

// An ask is answered with the approval to wait for, and the retry names it.
func TestInvoke_ApprovalRequiredThenRetriedUnderTheApproval(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get(HeaderSessionID); got != "sess-1" {
			t.Errorf("%s = %q, want sess-1", HeaderSessionID, got)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if len(body) != 3 {
			t.Errorf("body = %v, want tool_use_id, input and timeout_ms only", body)
		}
		if r.Header.Get(HeaderApprovalRef) == "ap-1" {
			_ = json.NewEncoder(w).Encode(InvokeResult{ToolUseID: "tu-1", Output: "sent"})
			return
		}
		w.WriteHeader(HTTPStatusFor(ErrorClassApprovalRequired))
		_, _ = w.Write([]byte(`{"class":"approval_required","message":"waits for approval","approval":{"id":"ap-1","consentable":true}}`))
	}))
	defer srv.Close()

	c := New(srv.URL)
	req := InvokeRequest{ToolUseID: "tu-1", SessionID: "sess-1"}
	_, err := c.Invoke(context.Background(), "tok", "send", req)
	var te *Error
	if !errors.As(err, &te) || !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("want approval_required, got %v", err)
	}
	if te.Approval == nil || te.Approval.ID != "ap-1" || !te.Approval.Consentable {
		t.Fatalf("approval = %+v, want ap-1, consentable", te.Approval)
	}

	req.ApprovalRef = te.Approval.ID
	got, err := c.Invoke(context.Background(), "tok", "send", req)
	if err != nil || got.Output != "sent" {
		t.Fatalf("retry = %+v, %v", got, err)
	}
	if _, err := c.InvokeStream(context.Background(), "tok", "send", req, StreamHandler{}); errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("the stream did not carry the approval: %v", err)
	}
}

// Several calls are asked about in one request, and answered one by one.
func TestAdmit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/admit/" || r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("request = %s %s as %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		if got := r.Header.Get(HeaderSessionID); got != "sess-1" {
			t.Errorf("%s = %q, want sess-1", HeaderSessionID, got)
		}
		raw, _ := io.ReadAll(r.Body)
		if want := `{"calls":[{"tool_id":"cat","input":{"path":"/files/a.md"}},{"tool_id":"send","input":null}]}`; string(raw) != want {
			t.Errorf("body = %s, want %s", raw, want)
		}
		_, _ = w.Write([]byte(`{"outcomes":["allowed","asked"],"approvals":[null,{"id":"ap-1","consentable":true}]}`))
	}))
	defer srv.Close()

	got, err := New(srv.URL).Admit(context.Background(), "tok", AdmitRequest{
		Calls:     []AdmitCall{{ToolID: "cat", Input: map[string]any{"path": "/files/a.md"}}, {ToolID: "send"}},
		SessionID: "sess-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := AdmitResponse{Outcomes: []Outcome{OutcomeAllowed, OutcomeAsked}, Approvals: []*Approval{nil, {ID: "ap-1", Consentable: true}}}
	if !reflect.DeepEqual(*got, want) {
		t.Errorf("Admit = %+v, want %+v", *got, want)
	}
}

// A consumer that cannot read the body of an ask must read a refusal.
func TestApprovalRequired_FallsBackToARefusal(t *testing.T) {
	if got := ErrorClassFromHTTPStatus(HTTPStatusFor(ErrorClassApprovalRequired)); got != ErrorClassUnauthorised {
		t.Errorf("fallback = %q, want %q", got, ErrorClassUnauthorised)
	}
}

func TestInvoke_ServerReturnsNonJSONErrorBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, "<html>upstream is down</html>")
	}))
	defer srv.Close()

	c := New(srv.URL)
	_, err := c.Invoke(context.Background(), "tok", "echo", InvokeRequest{
		ToolUseID: "tu-1",
	})
	var te *Error
	if !errors.As(err, &te) {
		t.Fatalf("err type = %T", err)
	}
	if te.Class != ErrorClassUpstreamUnavailable {
		t.Errorf("Class = %q", te.Class)
	}
	if !strings.Contains(te.Message, "upstream is down") {
		t.Errorf("Message = %q", te.Message)
	}
}

func TestInvoke_ContextCanceled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	c := New(srv.URL)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := c.Invoke(ctx, "tok", "echo", InvokeRequest{ToolUseID: "tu-1"})
	if !errors.Is(err, ErrCancelled) {
		t.Fatalf("want cancelled, got %v", err)
	}
}

func TestInvoke_MissingToolUseID(t *testing.T) {
	c := New("http://unused")
	_, err := c.Invoke(context.Background(), "tok", "echo", InvokeRequest{})
	if !errors.Is(err, ErrValidation) {
		t.Fatalf("want validation, got %v", err)
	}
}

func TestNew_DefaultsAndOptions(t *testing.T) {
	c := New("https://example.com/tools/v1/")
	if c.BaseURL() != "https://example.com/tools/v1" {
		t.Errorf("BaseURL = %q", c.BaseURL())
	}

	hc := &http.Client{Timeout: time.Second}
	c2 := New("x", WithHTTPClient(hc), WithUserAgent("ua-test"))
	if c2.httpClient != hc {
		t.Errorf("WithHTTPClient not applied")
	}
	if c2.userAgent != "ua-test" {
		t.Errorf("WithUserAgent not applied: %q", c2.userAgent)
	}
}

func TestError_InterfaceAndIs(t *testing.T) {
	e := &Error{Class: ErrorClassTimeout, Message: "boom"}
	if e.Error() != "timeout: boom" {
		t.Errorf("Error() = %q", e.Error())
	}
	if !errors.Is(e, ErrTimeout) {
		t.Errorf("errors.Is should match by class")
	}
	if errors.Is(e, ErrNotFound) {
		t.Errorf("errors.Is should not cross classes")
	}
	other := fmt.Errorf("not a tools error")
	if errors.Is(e, other) {
		t.Errorf("errors.Is should not match unrelated error")
	}
}

// The evidence of a call reads the same from a JSON response and a terminal
// SSE frame, on a result and on an error, and the key it ran under is sent.
func TestInvoke_EvidenceIsTheSameOnJSONAndSSE(t *testing.T) {
	const (
		result  = `{"tool_use_id":"tu-1","output":"OK","result":{"hours":37.50},"effects":[{"resource":"/channels/email/knut@acme.no","outcome":"applied","read_back":"/channels/messages/m1"}],"tokens_out":1,"truncated":false,"started_at":"2025-01-02T03:04:05Z","completed_at":"2025-01-02T03:04:06Z"}`
		failure = `{"class":"upstream_unavailable","message":"no answer","effects":[{"resource":"/channels/email/knut@acme.no","outcome":"unknown"}]}`
	)
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req InvokeRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.OperationKey != "goal-1/send/2026-W52" {
			t.Errorf("operation_key = %q, err %v", req.OperationKey, err)
		}
		sse := r.Header.Get("Accept") == "text/event-stream"
		switch {
		case sse && fail:
			writeSSE(w, "error", failure)
		case sse:
			writeSSE(w, "result", result)
		case fail:
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(failure))
		default:
			_, _ = w.Write([]byte(result))
		}
	}))
	defer srv.Close()

	c, ctx := New(srv.URL), context.Background()
	req := InvokeRequest{ToolUseID: "tu-1", OperationKey: "goal-1/send/2026-W52"}
	buffered, err := c.Invoke(ctx, "tok", "send", req)
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	streamed, err := c.InvokeStream(ctx, "tok", "send", req, StreamHandler{})
	if err != nil {
		t.Fatalf("InvokeStream: %v", err)
	}
	want := []Receipt{{Resource: "/channels/email/knut@acme.no", Outcome: ReceiptApplied, ReadBack: "/channels/messages/m1"}}
	if !reflect.DeepEqual(buffered, streamed) || !reflect.DeepEqual(buffered.Effects, want) {
		t.Errorf("buffered = %+v, streamed = %+v", buffered, streamed)
	}
	if string(buffered.Result) != `{"hours":37.50}` {
		t.Errorf("result = %s, want its bytes as sent", buffered.Result)
	}

	fail = true
	want = []Receipt{{Resource: "/channels/email/knut@acme.no", Outcome: ReceiptUnknown}}
	_, err = c.Invoke(ctx, "tok", "send", req)
	_, streamErr := c.InvokeStream(ctx, "tok", "send", req, StreamHandler{})
	for path, err := range map[string]error{"json": err, "sse": streamErr} {
		var te *Error
		if !errors.As(err, &te) || te.Class != ErrorClassUpstreamUnavailable || !reflect.DeepEqual(te.Effects, want) {
			t.Errorf("%s: err = %+v", path, err)
		}
	}
}

// everyCall makes each catalogue and invoke call once and returns its error.
func everyCall(ctx context.Context, c *Client) map[string]error {
	req := InvokeRequest{ToolUseID: "tu-1"}
	_, list := c.List(ctx, "tok", "")
	_, get := c.Get(ctx, "tok", "echo")
	_, invoke := c.Invoke(ctx, "tok", "echo", req)
	_, stream := c.InvokeStream(ctx, "tok", "echo", req, StreamHandler{})
	_, admit := c.Admit(ctx, "tok", AdmitRequest{Calls: []AdmitCall{{ToolID: "echo"}}})
	return map[string]error{"List": list, "Get": get, "Invoke": invoke, "InvokeStream": stream, "Admit": admit}
}

// However a call fails, the caller can branch on the class.
func TestEveryFailureIsAnError(t *testing.T) {
	partial := func(w http.ResponseWriter) {
		_, _ = io.WriteString(w, `{"tool_use_id":"tu`)
		_ = http.NewResponseController(w).Flush()
	}
	for name, tc := range map[string]struct {
		handler http.HandlerFunc
		want    error
	}{
		"deadline while reading the body": {func(w http.ResponseWriter, r *http.Request) { partial(w); <-r.Context().Done() }, ErrTimeout},
		"connection lost in the body":     {func(w http.ResponseWriter, _ *http.Request) { partial(w); panic(http.ErrAbortHandler) }, ErrUpstreamUnavailable},
		"refused without a body":          {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }, ErrUnauthorised},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()
			// A fresh deadline per call: everyCall would spend a shared one.
			client := New(srv.URL, WithHTTPClient(&http.Client{Timeout: 200 * time.Millisecond}))
			for call, err := range everyCall(t.Context(), client) {
				if !errors.Is(err, tc.want) {
					t.Errorf("%s = %v, want %v", call, err, tc.want)
				}
			}
		})
	}

	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	for call, err := range everyCall(t.Context(), New(gone.URL)) {
		if !errors.Is(err, ErrUpstreamUnavailable) {
			t.Errorf("no server: %s = %v", call, err)
		}
	}
	for call, err := range everyCall(t.Context(), New("://bad")) {
		if !errors.Is(err, ErrInternal) {
			t.Errorf("bad base URL: %s = %v", call, err)
		}
	}
}

func TestInvoke_RejectsWhatCannotBeSentOrRead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>") }))
	defer srv.Close()
	c := New(srv.URL)
	for name, tc := range map[string]struct {
		toolID string
		req    InvokeRequest
		want   error
	}{
		"no tool id":        {"", InvokeRequest{ToolUseID: "tu-1"}, ErrValidation},
		"input is not JSON": {"echo", InvokeRequest{ToolUseID: "tu-1", Input: map[string]any{"x": make(chan int)}}, ErrValidation},
		"reply is not JSON": {"echo", InvokeRequest{ToolUseID: "tu-1"}, ErrInternal},
	} {
		if _, err := c.Invoke(t.Context(), "tok", tc.toolID, tc.req); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
}

// A caller may index Outcomes and Approvals by call.
func TestAdmit_AnswersEveryCallOrFails(t *testing.T) {
	var reply string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, reply) }))
	defer srv.Close()
	for _, tc := range []struct {
		calls int
		reply string
		want  error
	}{
		{0, "", ErrValidation},
		{MaxAdmitCalls + 1, "", ErrValidation},
		{2, `{"outcomes":["allowed"]}`, ErrInternal},
		{2, `{"outcomes":["asked","asked"],"approvals":[{"id":"ap-1"}]}`, ErrInternal},
		{2, `{"outcomes":["asked","denied"]}`, nil},
	} {
		reply = tc.reply
		if _, err := New(srv.URL).Admit(t.Context(), "tok", AdmitRequest{Calls: make([]AdmitCall, tc.calls)}); !errors.Is(err, tc.want) {
			t.Errorf("%d calls, reply %s: %v, want %v", tc.calls, tc.reply, err, tc.want)
		}
	}
}

func TestMapTransportError_AsksTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := mapTransportError(ctx, errors.New("connection closed")); !errors.Is(err, ErrCancelled) {
		t.Errorf("err = %v, want cancelled", err)
	}
}

func TestError_NilAndBare(t *testing.T) {
	var none *Error
	if none.Error() != "<nil>" || !none.Is(nil) || none.Is(ErrTimeout) {
		t.Error("a nil *Error must read as nil and match nothing else")
	}
	if got := ErrTimeout.Error(); got != "timeout" {
		t.Errorf("Error() = %q, want the class alone", got)
	}
}

// A v1 caller's request and a v1 tool's entry and result are unchanged on the wire.
func TestEvidenceFieldsAreOmittedWhenUnset(t *testing.T) {
	for _, v := range []any{InvokeRequest{ToolUseID: "tu-1"}, ToolEntry{}, InvokeResult{}, Error{}} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		for _, field := range []string{"operation_key", "retry", "retry_window_s", "output_schema", "verify", "result", "effects"} {
			if strings.Contains(string(b), `"`+field+`"`) {
				t.Errorf("%T carries %s when unset: %s", v, field, b)
			}
		}
	}
}

func TestHTTPStatusFor_Roundtrip(t *testing.T) {
	classes := []ErrorClass{
		ErrorClassValidation,
		ErrorClassUnauthenticated,
		ErrorClassUnauthorised,
		ErrorClassNotFound,
		ErrorClassConflict,
		ErrorClassTimeout,
		ErrorClassCancelled,
		ErrorClassUpstreamUnavailable,
		ErrorClassInternal,
	}
	for _, c := range classes {
		s := HTTPStatusFor(c)
		got := ErrorClassFromHTTPStatus(s)
		if got != c {
			t.Errorf("roundtrip %q -> %d -> %q", c, s, got)
		}
	}
}

func TestInvoke_Headers(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header
		_, _ = w.Write([]byte(`{"handle":"/state/jobs/1"}`))
	}))
	defer srv.Close()

	req := InvokeRequest{ToolUseID: "tu-1", SessionID: "s", ApprovalRef: "a", GoalID: "g", Parent: "p"}
	res, err := New(srv.URL).Invoke(context.Background(), "tok", "run", req)
	if err != nil || res.Handle != "/state/jobs/1" {
		t.Fatalf("Invoke = %+v, %v", res, err)
	}
	for name, want := range map[string]string{HeaderSessionID: "s", HeaderApprovalRef: "a", HeaderGoalID: "g", HeaderParent: "p"} {
		if got.Get(name) != want {
			t.Errorf("%s = %q, want %q", name, got.Get(name), want)
		}
	}
	if _, err := New(srv.URL).Invoke(context.Background(), "tok", "run", InvokeRequest{ToolUseID: "tu-1"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{HeaderSessionID, HeaderApprovalRef, HeaderGoalID, HeaderParent} {
		if _, sent := got[http.CanonicalHeaderKey(name)]; sent {
			t.Errorf("%s is sent empty", name)
		}
	}
}
