package toolsclient

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc64"
	"io"
	"maps"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	rawUploadLimit = 48 << 20 // Match the web client's tested cutoff.
	attachmentMax  = 5 << 30
)

var (
	fileUUID  = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	crc64NVME = crc64.MakeTable(0x9a6c9329ac4bc9b5)
)

// AttachmentWrite is host-only state for a single write /files call. Keep it
// across approval and retries, and don't change the request or the attachment.
// The ID is minted if omitted. FileID and UploadID are filled by the client.
// Do not run two attempts on the same state concurrently.
type AttachmentWrite struct {
	Request          InvokeRequest
	Size             int64
	OperationID      string
	FileID, UploadID string
	SHA256           string
	Completing       bool // A Complete was attempted; retry it without reopening the upload.
}

// AttachmentSource holds the actual bytes and the host's credentials. FileAPI
// is the trusted DS File API base URL; tokens are passed without "Bearer ".
type AttachmentSource struct {
	Reader                io.ReaderAt
	FileAPI               string
	ToolsToken, FileToken string
	OnProgress            func(bytesSent int64)
}

type attachmentRecord struct {
	ID           string `json:"id"`
	State        string `json:"content_state"`
	Verification string `json:"content_verification"`
	Size         *int64 `json:"content_size"`
	SHA256       string `json:"content_sha256"`
}

func readAttachmentRecord(raw json.RawMessage, id string) (attachmentRecord, error) {
	var file attachmentRecord
	if err := json.Unmarshal(raw, &file); err != nil || !fileUUID.MatchString(file.ID) || (id != "" && file.ID != id) {
		return file, uncertainUpload()
	}
	switch {
	case file.State == "pending" && (file.Verification == "waiting" || file.Verification == "verifying" || file.Verification == "failed"),
		file.State == "ready" && file.Verification == "verified":
		return file, nil
	default:
		return file, uncertainUpload()
	}
}

// WriteAttachment handles an attachment-backed write for a host. It returns
// approval_required before sending bytes when the usual write policy asks.
// Retry with the same state (and ApprovalRef when asked). The model only sees
// the returned InvokeResult, never this transport state or upload URLs.
func (c *Client) WriteAttachment(ctx context.Context, w *AttachmentWrite, src AttachmentSource) (result *InvokeResult, err error) {
	if w == nil || src.Reader == nil || src.FileAPI == "" || src.FileToken == "" || w.Size < 0 || w.Size > attachmentMax {
		return nil, &Error{Class: ErrorClassValidation, Message: "provide the file bytes, their size (up to 5 GiB), and DS File credentials"}
	}
	started := time.Now().UTC()
	defer func() {
		if result != nil {
			result.StartedAt, result.CompletedAt = started, time.Now().UTC()
		}
	}()
	if w.OperationID == "" {
		var id [16]byte
		rand.Read(id[:])
		id[6], id[8] = id[6]&0x0f|0x40, id[8]&0x3f|0x80
		w.OperationID = fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
	}
	h := sha256.New()
	crc := crc64.New(crc64NVME)
	var hash io.Writer = h
	if w.Size > rawUploadLimit {
		hash = io.MultiWriter(h, crc)
	}
	n, err := io.Copy(hash, io.NewSectionReader(ctxReaderAt{ctx, src.Reader}, 0, w.Size))
	if err != nil {
		return nil, fmt.Errorf("read attachment: %w", err)
	}
	digest := hex.EncodeToString(h.Sum(nil))
	if n != w.Size || (w.SHA256 != "" && w.SHA256 != digest) {
		return nil, &Error{Class: ErrorClassValidation, Message: "attachment bytes changed or do not match the declared size"}
	}
	w.SHA256 = digest

	files := New(src.FileAPI, WithHTTPClient(c.httpClient), WithUserAgent(c.userAgent))
	var record json.RawMessage
	if w.FileID == "" {
		record, err = c.prepareAttachment(ctx, w, src.ToolsToken)
	} else if fileUUID.MatchString(w.FileID) {
		record, err = files.fileRequest(ctx, src.FileToken, http.MethodGet, w.filePath(), nil)
	} else {
		return nil, &Error{Class: ErrorClassValidation, Message: "invalid DS File ID in attachment write state"}
	}
	if err != nil {
		return nil, err
	}
	prior, err := readAttachmentRecord(record, w.FileID)
	if err != nil {
		return nil, err
	}
	w.FileID = prior.ID
	switch prior.Verification {
	case "verified", "verifying":
		return files.confirmAttachment(ctx, w, src.FileToken, record)
	case "failed":
		// The prior upload is definitively not publishable. Only here is it
		// safe to open a new multipart attempt after completing one.
		w.UploadID, w.Completing = "", false
	}

	if w.Size > rawUploadLimit {
		record, err = files.uploadParts(ctx, w, src, crc.Sum64())
	} else {
		record, err = files.putAttachment(ctx, w, src)
	}
	if after, rerr := readAttachmentRecord(record, w.FileID); err == nil && rerr == nil && after.Verification != "waiting" {
		return files.confirmAttachment(ctx, w, src.FileToken, record)
	}
	// A failed/missing reply does not tell us whether the bytes landed. Read
	// the same record; never restart an upload while it is being verified.
	if ctx.Err() == nil {
		if saved, getErr := files.fileRequest(ctx, src.FileToken, http.MethodGet, w.filePath(), nil); getErr == nil {
			if after, rerr := readAttachmentRecord(saved, w.FileID); rerr == nil {
				if after.Verification != "waiting" {
					return files.confirmAttachment(ctx, w, src.FileToken, saved)
				}
				var rejected *Error
				if errors.As(err, &rejected) && (rejected.HTTPStatus == http.StatusNotFound ||
					(w.Completing && rejected.HTTPStatus == http.StatusUnprocessableEntity)) {
					// The file is still waiting and storage could not finish this
					// attempt. A retry can open a fresh upload on the same file.
					w.UploadID, w.Completing = "", false
				}
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("attachment upload not confirmed: %w", err)
	}
	return nil, uncertainUpload()
}

func (c *Client) confirmAttachment(ctx context.Context, w *AttachmentWrite, token string, record json.RawMessage) (*InvokeResult, error) {
	// Verification is durable on DS File; timing out here does not undo it.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	delay := time.Second
	for {
		file, err := readAttachmentRecord(record, w.FileID)
		if err != nil {
			return nil, err
		}
		switch file.Verification {
		case "verified":
			return w.receipt(record, file)
		case "failed":
			return nil, &Error{Class: ErrorClassValidation, Message: "DS File rejected the attachment because its bytes did not match; retry with the original file"}
		case "verifying":
			if err := waitForAttachment(ctx, delay); err != nil {
				return nil, uncertainUpload()
			}
			record, err = c.fileRequest(ctx, token, http.MethodGet, w.filePath(), nil)
			if err != nil {
				return nil, fmt.Errorf("attachment verification not confirmed: %w", err)
			}
			delay = min(2*delay, 5*time.Second)
		default:
			return nil, uncertainUpload()
		}
	}
}

func waitForAttachment(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type ctxReaderAt struct {
	ctx context.Context
	io.ReaderAt
}

func (r ctxReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.ReaderAt.ReadAt(p, off)
}

func (c *Client) prepareAttachment(ctx context.Context, w *AttachmentWrite, token string) (json.RawMessage, error) {
	buf, err := json.Marshal(map[string]any{
		"input": w.Request.Input, "operation_id": w.OperationID, "size": w.Size, "sha256": w.SHA256,
	})
	if err != nil {
		return nil, err
	}
	req, err := c.newRequest(ctx, http.MethodPost, c.baseURL+"/tools/write/uploads/", token, bytes.NewReader(buf))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	w.Request.setHeaders(req.Header)
	var record json.RawMessage
	err = c.doJSON(req, &record)
	return record, err
}

func (w *AttachmentWrite) filePath() string { return "/file/" + w.FileID + "/" }

func (c *Client) fileRequest(ctx context.Context, token, method, path string, body any, headers ...http.Header) (json.RawMessage, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	req, err := c.newRequest(ctx, method, c.baseURL+path, token, r)
	if err != nil {
		return nil, err
	}
	if r != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method == http.MethodGet {
		req.Header.Set("Cache-Control", "no-cache")
	}
	for _, h := range headers {
		maps.Copy(req.Header, h)
	}
	var record json.RawMessage
	err = c.doJSON(req, &record)
	return record, err
}

func (c *Client) putAttachment(ctx context.Context, w *AttachmentWrite, src AttachmentSource) (json.RawMessage, error) {
	var body io.Reader = io.NewSectionReader(src.Reader, 0, w.Size)
	if src.OnProgress != nil {
		body = &uploadProgress{Reader: body, report: src.OnProgress}
	}
	req, err := c.newRequest(ctx, http.MethodPut, c.baseURL+w.filePath()+"content/", src.FileToken, body)
	if err != nil {
		return nil, err
	}
	req.ContentLength = w.Size
	if w.Size == 0 {
		req.Body = http.NoBody
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("If-None-Match", "*")
	var record json.RawMessage
	err = c.doJSON(req, &record)
	return record, err
}

type uploadProgress struct {
	io.Reader
	sent   int64
	report func(int64)
}

func (r *uploadProgress) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.sent += int64(n)
		r.report(r.sent)
	}
	return n, err
}

func (w *AttachmentWrite) receipt(data json.RawMessage, file attachmentRecord) (*InvokeResult, error) {
	if file.Size == nil || *file.Size != w.Size || !strings.EqualFold(w.SHA256, file.SHA256) {
		return nil, uncertainUpload()
	}
	output, err := json.Marshal(map[string]any{
		"action": "created", "path": "/files", "resolved_path": "/files/" + w.FileID, "data": data,
		"_meta": map[string]any{"source": "files", "content_uploaded": true},
	})
	if err != nil {
		return nil, err
	}
	return &InvokeResult{ToolUseID: w.Request.ToolUseID, Output: string(output)}, nil
}

func uncertainUpload() error {
	return &Error{Class: ErrorClassUpstreamUnavailable, Message: "DS File has not confirmed the attachment; retry using the same operation state"}
}
