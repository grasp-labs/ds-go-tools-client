// Package toolsclient is the shared contract between ds-tools (the tool
// execution service) and ds-mcp (the LLM gateway / MCP server).
//
// The package is intentionally tiny: it defines the wire types, the
// service interface ds-tools implements, and an HTTP client ds-mcp
// consumes. A contract change is a single PR here plus a go.mod bump on
// both sides.
//
// The canonical contract description lives in `harness_design.md` §0;
// this package is the executable form of that contract.
package toolsclient

import (
	"encoding/json"
	"time"
)

// Effect classifies what a tool does to the resource it addresses. It is
// the catalogue's authoritative answer to "does calling this change
// anything", which consumers need in order to gate dispatch without
// maintaining their own list of verb names.
//
// The criterion, so classification is not a judgement call: a tool is
// EffectWrite when it changes, removes, or actuates the resource it
// addresses, or creates new persistent resources *as its product*. It is
// EffectRead when it only observes — even if delivering what it observed
// produces a derived artifact.
//
// That last clause is load-bearing. A read whose result overflows the
// inline budget is persisted to DS File and returned via
// InvokeResult.ArtifactFileID; the dispatcher does this for any tool,
// including a plain resource read. Such an artifact is delivery of
// content the caller already asked for, not mutation of what was
// addressed, so it does not make the tool EffectWrite.
//
// The empty string is not a valid classification. Consumers MUST treat an
// unset Effect as EffectWrite: an unclassified tool is potentially
// side-effecting, and failing closed is what lets this field roll out
// without a breaking release.
type Effect string

const (
	EffectRead  Effect = "read"
	EffectWrite Effect = "write"
)

// Retry is what the catalogue promises about repeating a call whose outcome
// the caller does not know: a timeout, a lost reply, a restart.
//
//   - RetrySafe: the call changes nothing, so it may be repeated freely.
//   - RetryDeduplicated: repeated under the same operation key with the same
//     Input by the same caller, the owning service acts once in its tenant
//     and returns the original outcome, for ToolEntry.RetryWindowS after the
//     first call. Changed Input or another caller under that key is refused.
//     Past the window, reconcile.
//   - RetryReconcile: read the effect back before any retry.
//   - RetryNever: neither holds. Not for unattended use.
//
// Consumers MUST treat an unset Retry as RetryNever.
type Retry string

const (
	RetrySafe         Retry = "safe"
	RetryDeduplicated Retry = "deduplicated"
	RetryReconcile    Retry = "reconcile"
	RetryNever        Retry = "never"
)

// Verify says how an effect of a tool is read back: invoke ToolID with
// Receipt.ReadBack as the Input property Ref.
//
// ByKey is the reference for a call that left no receipt: a template with
// {key} where the URL-escaped operation key goes.
type Verify struct {
	ToolID string `json:"tool_id"`
	Ref    string `json:"ref"`
	ByKey  string `json:"by_key,omitempty"`
}

// ToolEntry is the catalogue record for a single tool. It is what
// ds-mcp's sync job pulls down and caches.
//
// SourceVersion is an opaque monotonic value owned by ds-tools. ds-mcp
// stores the highest SourceVersion it has seen and passes it back as
// `since_version` on the next List call. Do not parse or compare its
// shape; only compare for equality and "is non-empty".
//
// Descriptions is keyed by ISO 639-1 language code. "en" is required;
// other languages are optional.
//
// InputSchema is a decoded JSON Schema. Callers that need to validate
// inputs should re-marshal it and feed to their schema validator.
//
// ResourceKey names the InputSchema property that identifies what the
// call addresses — "path" for the resource verbs, but deliberately not
// assumed: websearch addresses no platform resource and leaves this
// empty, grep takes an optional "path" alongside its required "query",
// and generate_image requires "prompt" with "path" naming only a
// destination container. A consumer that hardcodes "path" mis-reads all
// three, which is why the catalogue states it per tool. A dot goes into an
// object, through lists: report's "sections.visual" is the visual of every
// section.
//
// Resource is the path every call addresses, for a tool that takes none: "/work"
// for exec. A tool has a ResourceKey, a Resource or neither.
//
// Reads names the properties, as ResourceKey does, that hold paths the call
// reads besides: "body.source" for write, "links" and "attachments" for send. In
// these only a string that begins with "/" is a path, since the same property
// may hold something else for another resource; the tool must refuse to read any
// other. Read all three with Paths.
//
// OutputSchema is the versioned JSON Schema InvokeResult.Result validates
// against. A tool without one returns no Result.
//
// Actions is what a call takes at the services behind the tool, per path. It is
// empty for a tool that takes none. tools:invokeTool on the tool itself
// is taken by every call, so it is not listed.
type ToolEntry struct {
	ToolID              string            `json:"tool_id"`
	Name                string            `json:"name"`
	Descriptions        map[string]string `json:"descriptions"`
	InputSchema         map[string]any    `json:"input_schema"`
	OutputSchema        map[string]any    `json:"output_schema,omitempty"`
	Effect              Effect            `json:"effect"`
	Retry               Retry             `json:"retry,omitempty"`
	RetryWindowS        int64             `json:"retry_window_s,omitempty"`
	Verify              *Verify           `json:"verify,omitempty"`
	ResourceKey         string            `json:"resource_key,omitempty"`
	Resource            string            `json:"resource,omitempty"`
	Reads               []string          `json:"reads,omitempty"`
	Actions             []ToolAction      `json:"actions,omitempty"`
	Tags                []string          `json:"tags"`
	Cost                int               `json:"cost"`
	SupportsStreaming   bool              `json:"supports_streaming"`
	MaxResultTokens     int               `json:"max_result_tokens"`
	SchemaTokenEstimate int               `json:"schema_token_estimate"`
	SourceVersion       string            `json:"source_version"`
	ModifiedAt          time.Time         `json:"modified_at"`
}

// ToolAction is what a call takes on the paths Path matches. Entries may share a
// Path, and a call takes all that match.
//
// Effect is the PathUse.Effect of the paths the entry is for; empty is the
// tool's own. So what write takes to change a file is not granted on its source.
// An entry without a Path is taken by every call: query stores a large result,
// wherever the data is.
//
// In Path, {name} is one segment and {name...} the rest. Resource is the CRN the
// Actions are checked on, with the same names filled in:
//
//	{Path: "/config/workflows/{id}", Actions: ["config:getWorkflow"], Resource: "crn:aic:*:config::workflow:{id}"}
//
// Conditions is the statement's: operator, key, values, with the names filled in
// too. It narrows a Resource that cannot name the thing itself:
//
//	{Path: "/files/{id}", Actions: ["file:getFile"], Resource: "crn:aic:*:file::file:**",
//		Conditions: {"StringEquals": {"file:id": ["{id}"]}}}
type ToolAction struct {
	Path       string                         `json:"path,omitempty"`
	Effect     Effect                         `json:"effect,omitempty"`
	Actions    []string                       `json:"actions"`
	Resource   string                         `json:"resource"`
	Conditions map[string]map[string][]string `json:"conditions,omitempty"`
}

// ListResponse is the page returned from the List endpoint.
//
// NextPageToken is nil when there are no further pages. Callers should
// feed a non-nil NextPageToken back as `since_version` on the next call
// (the server treats them as interchangeable cursors).
type ListResponse struct {
	Data          []ToolEntry `json:"data"`
	NextPageToken *string     `json:"next_page_token"`
}

// InvokeRequest is the body of POST /tools/{tool_id}/invoke.
//
// ToolUseID is supplied by the caller (ds-mcp uses the model's
// tool_use_id) and names the call.
//
// OperationKey is one identity per intended effect. The caller persists it
// before dispatch and repeats it on every retry of that effect, across
// restarts; a new occurrence takes a new key. What repeating it guarantees is
// the tool's ToolEntry.Retry. When empty, ToolUseID is the key.
//
// Input is the validated argument object for the tool.
//
// TimeoutMS is a *server-side* budget hint. The client's context.Context
// deadline governs the wall-clock cap on the client side; they are
// independent. Set both. A zero TimeoutMS lets the server pick a default.
//
// SessionID is the conversation the call is made in, sent as X-Session-Id. A
// consent given for one conversation counts for the calls that name it.
//
// ApprovalRef is the id of the approval this call runs under, sent as
// X-Approval-Ref: set it when retrying a call that was answered with
// ErrorClassApprovalRequired, once that approval is approved. It works once,
// for the caller, tool and Input the approval was asked for.
//
// GoalID is the goal the call serves, sent as X-Goal-ID, when that is not the
// session's own: /work is the goal's, so a later run finds the files of the one
// before.
//
// Parent is the lineage of the run that starts an agent with this call, sent as
// X-DS-Parent and passed on unchanged. The gateway sets it, never the model.
type InvokeRequest struct {
	ToolUseID    string         `json:"tool_use_id"`
	OperationKey string         `json:"operation_key,omitempty"`
	Input        map[string]any `json:"input"`
	TimeoutMS    int            `json:"timeout_ms"`
	SessionID    string         `json:"-"`
	ApprovalRef  string         `json:"-"`
	GoalID       string         `json:"-"`
	Parent       string         `json:"-"`
}

// The headers InvokeRequest.SessionID, ApprovalRef, GoalID and Parent travel in.
// They are not in the body, so a server must read them from here.
const (
	HeaderSessionID   = "X-Session-Id"
	HeaderApprovalRef = "X-Approval-Ref"
	HeaderGoalID      = "X-Goal-ID"
	HeaderParent      = "X-DS-Parent"
)

// AdmitRequest names calls that are about to be made one after another, so
// that a person is asked once for those that need an approval and address the
// same thing.
//
// SessionID is the conversation, as InvokeRequest.SessionID.
type AdmitRequest struct {
	Calls     []AdmitCall `json:"calls"`
	SessionID string      `json:"-"`
}

// AdmitCall is one call: the tool and the Input it will be invoked with.
type AdmitCall struct {
	ToolID string         `json:"tool_id"`
	Input  map[string]any `json:"input"`
}

// MaxAdmitCalls is the most calls one AdmitRequest may name.
const MaxAdmitCalls = 50

// AdmitResponse answers an AdmitRequest. Outcomes[i] is the answer for
// Calls[i]. Nothing ran.
//
// Approvals[i] is the approval an OutcomeAsked Calls[i] waits for, and nil for
// any other call. Calls that address the same thing wait for the same one;
// calls that address different things never do, since different people may
// answer for them. Once a call's approval is approved, invoke it with
// InvokeRequest.ApprovalRef set to its id, and every other call without.
// Approvals is nil when no call waits, and when any call is OutcomeDenied:
// nothing was asked then.
type AdmitResponse struct {
	Outcomes  []Outcome   `json:"outcomes"`
	Approvals []*Approval `json:"approvals,omitempty"`
}

// Outcome is what the rules say of a call.
type Outcome string

const (
	OutcomeAllowed Outcome = "allowed" // runs when invoked
	OutcomeAsked   Outcome = "asked"   // runs once a person has approved it
	OutcomeDenied  Outcome = "denied"  // never runs
)

// InvokeResult is the terminal payload of a tool execution.
//
// Output is the assistant-visible string and is always text. A tool that
// produces a binary result (a generated image, a rendered document, a
// large export) stores the payload in DS File (POST /file/ on DS File API
// v2) under the caller's bearer — so DS File's native owner/viewer ACLs
// govern the artifact — and returns the DS File UUID via ArtifactFileID,
// with a short human/model-readable summary of what was produced in
// Output. A storage URI (S3, GCS, presigned, or otherwise) must never
// appear in the result; the tool's actual storage backend is its own
// implementation detail behind DS File.
//
// ArtifactFileID is empty when there is no artifact. ArtifactContentType
// is the file's DS File content type, so a client renders or offers it
// without reading it first; empty means unknown.
//
// Truncated indicates the dispatcher capped the output at
// ToolEntry.MaxResultTokens. A tool that knows its result will exceed
// MaxResultTokens may pre-emptively persist the full result to DS File,
// set ArtifactFileID, put a stable summary stub in Output, and set
// Truncated.
//
// Output is for people and models. Result and Effects are the evidence: what
// one step binds from another and what a check is proven on, never parsed
// from Output. Result validates against ToolEntry.OutputSchema. Effects holds
// one Receipt per effect of the call.
//
// Handle is set when the work goes on after the call has returned: the path
// that status reads until the work has ended, such as /state/jobs/<id> or
// /work/.exec/<id>.
type InvokeResult struct {
	ToolUseID           string          `json:"tool_use_id"`
	Output              string          `json:"output"`
	Result              json.RawMessage `json:"result,omitempty"`
	Effects             []Receipt       `json:"effects,omitempty"`
	Handle              string          `json:"handle,omitempty"`
	ArtifactFileID      string          `json:"artifact_file_id,omitempty"`
	ArtifactContentType string          `json:"artifact_content_type,omitempty"`
	TokensOut           int             `json:"tokens_out"`
	Truncated           bool            `json:"truncated"`
	StartedAt           time.Time       `json:"started_at"`
	CompletedAt         time.Time       `json:"completed_at"`
}

// Receipt is what a call did to one resource.
//
// Resource is what the effect addressed and Version what it left there, when
// the resource is versioned. ReadBack is the reference that reads the effect
// back through ToolEntry.Verify. It is never a bearer token or a signed URL.
type Receipt struct {
	Resource string         `json:"resource"`
	Version  string         `json:"version,omitempty"`
	Outcome  ReceiptOutcome `json:"outcome"`
	ReadBack string         `json:"read_back,omitempty"`
}

// ReceiptOutcome is how one effect ended.
type ReceiptOutcome string

const (
	ReceiptApplied ReceiptOutcome = "applied" // the owning service confirmed it
	ReceiptRefused ReceiptOutcome = "refused" // the owning service declined; nothing changed
	ReceiptFailed  ReceiptOutcome = "failed"  // it was attempted and confirmed not applied
	ReceiptUnknown ReceiptOutcome = "unknown" // it may have applied: settle it before any retry
)

// StartEvent is the payload of the SSE `start` frame. It carries the
// server's view of when execution began, for client-side timing.
type StartEvent struct {
	StartedAt time.Time `json:"started_at"`
}

// ChunkEvent is the payload of the SSE `chunk` frame. Each chunk is a
// piece of progressive output; concatenating Text from every chunk in
// order yields the streamed body. The terminal `result` frame's Output
// is authoritative.
type ChunkEvent struct {
	Text string `json:"text"`
}
