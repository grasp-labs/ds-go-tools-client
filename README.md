# ds-go-tools-client

![Build](https://github.com/grasp-labs/ds-go-tools-client/actions/workflows/ci.yaml/badge.svg)
[![Go Report Card](https://goreportcard.com/badge/github.com/grasp-labs/ds-go-tools-client)](https://goreportcard.com/report/github.com/grasp-labs/ds-go-tools-client)
[![codecov](https://codecov.io/gh/grasp-labs/ds-go-tools-client/branch/main/graph/badge.svg)](https://codecov.io/gh/grasp-labs/ds-go-tools-client)
[![GitHub release](https://img.shields.io/github/v/release/grasp-labs/ds-go-tools-client)](https://github.com/grasp-labs/ds-go-tools-client/releases)
![License](https://img.shields.io/github/license/grasp-labs/ds-go-tools-client?cacheSeconds=60)

The shared Go contract between **ds-tools** (the tool execution service) and
**ds-mcp** (the LLM gateway / MCP server).

This module is intentionally tiny. It contains:

| File                 | Purpose                                                          |
|----------------------|------------------------------------------------------------------|
| `types.go`           | Wire types: `ToolEntry`, `InvokeRequest`, `InvokeResult`, etc.   |
| `errors.go`          | `ErrorClass` enum, `*Error` type, sentinels, status mapping.     |
| `service.go`         | `Service` interface — what ds-tools implements.                  |
| `client.go`          | HTTP client — what ds-mcp consumes.                              |
| `client_stream.go`   | SSE consumer for streaming tool invocations.                     |
| `client_file.go`     | `WriteAttachment`: writes a host's attachment to DS File.        |
| `client_file_parts.go` | Multipart upload for `WriteAttachment`.                        |
| `paths.go`           | `ToolEntry.Paths` and `PlainPath`: the paths a call names.       |

A contract change is a single PR here plus a `go.mod` bump on both sides.

The canonical contract description lives in `harness_design.md` §0; this
module is the executable form of that contract.

## Versioning

Strict semver: any breaking change to a wire type or to a public function
signature requires a major bump.

Adding new optional JSON fields to existing types is *not* a breaking
change. The client deliberately tolerates unknown fields when decoding
server responses.

**Result contract for goals.** Versioned here first, as optional fields:
`retry`, `retry_window_s`, `output_schema` and `verify` (`tool_id`, `ref`,
`by_key`) on `ToolEntry`, `operation_key` on `InvokeRequest`, `result` and
`effects[]` on `InvokeResult`, and `effects[]` on `Error`. A tool carries a
field once `ds-tools` passes its tests for it.
`handle` on `InvokeResult` is versioned here and not returned yet.
**Target:** progress events for long operations. See
`ds-tools/docs/autonomous-execution.md`.

**What a call addresses.** `ToolEntry.Paths(input)` is the one reading of
`resource_key`, `resource` and `reads`. Everything that decides on a call uses it: the
rules, an agent's fence, approvals and writes to one resource at a time.

**Actions per path.** `ToolEntry.actions` lists the ds-iam actions a call takes,
by path, with the CRN they are checked on and the conditions that narrow it. `ds-config` compiles an agent's policy
from it. A tool that names a path and lists none has not declared them yet:
refuse to compile a grant for it.

## For ds-mcp (the consumer)

```go
import toolsclient "github.com/grasp-labs/ds-go-tools-client"

// Bound each call with its ctx. An http.Client Timeout covers the whole
// request, so it also cuts off streams and attachment uploads.
c := toolsclient.New(
    "https://tools.example.com/tools/v1",
    toolsclient.WithUserAgent("ds-mcp/" + buildinfo.Version),
)

// Sync job — pull the catalogue since the last seen version.
page, err := c.List(ctx, bearer, lastSeenVersion)
if err != nil {
    return fmt.Errorf("list tools: %w", err)
}
for _, entry := range page.Data {
    cache.Put(entry)
}

// Dispatcher — invoke a tool.
res, err := c.Invoke(ctx, bearer, toolID, toolsclient.InvokeRequest{
    ToolUseID:    modelToolUseID,
    OperationKey: operationKey, // the same on every retry of this effect
    Input:        args,
    TimeoutMS:    8000,
})
if err != nil {
    var te *toolsclient.Error
    if errors.As(err, &te) && te.Class == toolsclient.ErrorClassTimeout {
        // tool timed out — surface to the model as a tool error
    }
    return err
}
```

### Streaming

```go
res, err := c.InvokeStream(ctx, bearer, toolID, req, toolsclient.StreamHandler{
    OnStart: func(s toolsclient.StartEvent) {
        log.Info("tool started", "at", s.StartedAt)
    },
    OnChunk: func(text string) {
        // forward to the model client immediately
        modelStream.Write(text)
    },
})
if err != nil {
    // a server-side error event surfaces here as *toolsclient.Error
    return err
}
// res is the terminal result (output, tokens, completed_at, …)
```

The terminal `result` and `error` frames are **not** delivered via
callbacks — they're returned from `InvokeStream`. This keeps the
"did the call succeed?" question on the return path, where Go callers
expect it.

### Writing an attachment

When the model calls `write /files` with `body.attachment`, look up that
reference in the host's attachments and call `WriteAttachment` instead of
`Invoke`. Pass the original write arguments and an immutable `io.ReaderAt`
(for example an open file) and its size. DS Tools and DS File use the caller's
tokens for their respective APIs.

```go
state := &toolsclient.AttachmentWrite{Request: req, Size: size}
result, err := c.WriteAttachment(ctx, state, toolsclient.AttachmentSource{
    Reader: file, FileAPI: fileAPI, ToolsToken: toolsToken, FileToken: fileToken,
})
```

Keep `state` and the same source across retries; set `state.Request.ApprovalRef`
if a person approves the call. Only a DS File record with the verified size
and SHA-256 goes to the model. Multipart verification may outlive the request;
retrying with the same state checks that upload instead of starting another.
If a lost preparation reply consumed a one-time approval, request approval
again with the same operation ID so DS File can recover the same destination.
The host can show progress via `OnProgress`; it should not pass credentials or
transport state to the model. Set a context deadline appropriate for the file.

### Error handling

Every error returned from the client is either a `*toolsclient.Error`
(server-side failure, parsed from JSON body or SSE `error` frame) or a
transport-level error wrapped into `*toolsclient.Error` with class
`upstream_unavailable` / `timeout` / `cancelled` (see
`mapTransportError`). The one exception is a failure of your own
`AttachmentSource.Reader`, which is wrapped as it is.

A call that a rule says a person must approve first returns
`approval_required` with `Error.Approval` (`ID`, `Consentable`). Nothing ran.
Once the approval is approved, retry the same call with
`InvokeRequest.ApprovalRef` set to its id. `InvokeRequest.SessionID` names the
conversation, so a consent given for it counts.

`Client.Admit` asks about several calls before any is made, so a person is
asked once for those that address the same thing. `AdmitResponse.Outcomes`
answers each call (`allowed`, `asked`, `denied`) and `Approvals` names, per
call, the approval an asked one waits for. Invoke those with `ApprovalRef` set,
and the others without.

You can branch on the class via sentinel matching:

```go
switch {
case errors.Is(err, toolsclient.ErrTimeout):
    // the outcome is unknown: ToolEntry.Retry says whether to repeat it
case errors.Is(err, toolsclient.ErrUnauthenticated):
    // refresh token
case errors.Is(err, toolsclient.ErrUnauthorised):
    // denied by policy: a new token does not help
case errors.Is(err, toolsclient.ErrUpstreamUnavailable):
    // circuit break
}
```

## For ds-tools (the implementer)

Implement the `Service` interface, then wire it behind Echo routes that
deserialise into the shared types.

```go
import toolsclient "github.com/grasp-labs/ds-go-tools-client"

type registryService struct {
    store     registry.Store
    dispatcher dispatcher.Runner
}

var _ toolsclient.Service = (*registryService)(nil)

func (s *registryService) List(ctx context.Context, sinceVersion string) (*toolsclient.ListResponse, error) {
    return s.store.List(ctx, sinceVersion)
}

func (s *registryService) Get(ctx context.Context, toolID string) (*toolsclient.ToolEntry, error) {
    return s.store.Get(ctx, toolID)
}

func (s *registryService) Invoke(
    ctx context.Context,
    toolID string,
    req toolsclient.InvokeRequest,
    emit toolsclient.InvokeEmitter,
) (*toolsclient.InvokeResult, error) {
    return s.dispatcher.Run(ctx, dispatcher.Job{
        ToolID:       toolID,
        ToolUseID:    req.ToolUseID,
        OperationKey: req.OperationKey,
        Input:        req.Input,
        TimeoutMS:    req.TimeoutMS,
    }, emit)
}
```

Every route ends in a slash (`/tools/`, `/tools/{tool_id}/`,
`/tools/{tool_id}/invoke/`, `/admit/`); the client calls exactly those.

The HTTP handler is responsible for choosing JSON-vs-SSE based on the
`Accept` header and translating `*toolsclient.Error` (or other errors)
to the right HTTP status via `toolsclient.HTTPStatusFor`.

```go
func (h *Handler) invoke(c echo.Context) error {
    var req toolsclient.InvokeRequest
    if err := c.Bind(&req); err != nil {
        return respondError(c, &toolsclient.Error{
            Class:   toolsclient.ErrorClassValidation,
            Message: err.Error(),
        })
    }
    // These travel as headers, so Bind does not set them. Approvals are
    // decided on them here, before Service.Invoke.
    req.SessionID = c.Request().Header.Get(toolsclient.HeaderSessionID)
    req.ApprovalRef = c.Request().Header.Get(toolsclient.HeaderApprovalRef)
    req.GoalID = c.Request().Header.Get(toolsclient.HeaderGoalID)
    req.Parent = c.Request().Header.Get(toolsclient.HeaderParent)
    if strings.Contains(c.Request().Header.Get("Accept"), "text/event-stream") {
        return h.streamSSE(c, req)
    }
    return h.runJSON(c, req)
}

func respondError(c echo.Context, err *toolsclient.Error) error {
    return c.JSON(toolsclient.HTTPStatusFor(err.Class), err)
}
```

### SSE wire format

```
event: start
data: {"started_at":"2025-01-02T03:04:05Z"}

event: chunk
data: {"text":"hello"}

event: chunk
data: {"text":" world"}

event: result
data: {"tool_use_id":"tu-1","output":"hello world","tokens_out":2, ...}
```

On failure, the terminal frame is `event: error` with a JSON body
matching `toolsclient.Error`. The client parses this and returns it as
the call's error.

Unknown event names (e.g. a future `progress`) are silently ignored by
the client so the server can add new event types without a client bump.

## Local dev

```
go vet ./...
go test -race ./...
```

## Module path

```
github.com/grasp-labs/ds-go-tools-client
```

Package name: `toolsclient`.
