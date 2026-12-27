package toolsclient

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

type uploadParts struct {
	ID       string `json:"upload_id"`
	PartSize int64  `json:"part_size"`
	Parts    []struct {
		Number int64  `json:"number"`
		URL    string `json:"url"`
	} `json:"parts"`
}

func (c *Client) uploadParts(ctx context.Context, w *AttachmentWrite, src AttachmentSource, checksum uint64) (json.RawMessage, error) {
	if w.Completing && w.UploadID != "" {
		return c.completeParts(ctx, w, src.FileToken, checksum)
	}
	path := w.filePath() + "uploads/"
	method := http.MethodGet
	var body any
	var headers http.Header
	if w.UploadID == "" {
		method, body = http.MethodPost, map[string]int64{"size": w.Size}
		headers = http.Header{"If-None-Match": {"*"}}
	} else {
		path += url.PathEscape(w.UploadID) + "/"
	}
	raw, err := c.fileRequest(ctx, src.FileToken, method, path, body, headers)
	if err != nil {
		return nil, err
	}
	var upload uploadParts
	if err := json.Unmarshal(raw, &upload); err != nil || upload.ID == "" || upload.ID == "." || upload.ID == ".." ||
		upload.PartSize <= 0 || (w.UploadID != "" && upload.ID != w.UploadID) {
		return nil, uncertainUpload()
	}
	w.UploadID = upload.ID
	partCount := 1 + (w.Size-1)/upload.PartSize
	if partCount > 10000 || (method == http.MethodPost && int64(len(upload.Parts)) != partCount) {
		return nil, uncertainUpload()
	}
	seen := make(map[int64]bool, len(upload.Parts))
	sent := w.Size
	for _, p := range upload.Parts {
		if p.Number < 1 || p.Number > partCount || seen[p.Number] {
			return nil, uncertainUpload()
		}
		seen[p.Number] = true
		sent -= min(upload.PartSize, w.Size-(p.Number-1)*upload.PartSize)
	}
	for _, p := range upload.Parts {
		off := (p.Number - 1) * upload.PartSize
		n := min(upload.PartSize, w.Size-off)
		if err := c.putAttachmentPart(ctx, p.URL, io.NewSectionReader(src.Reader, off, n)); err != nil {
			return nil, err // The next attempt requests only missing parts.
		}
		sent += n
		if src.OnProgress != nil {
			src.OnProgress(sent)
		}
	}
	w.Completing = true
	return c.completeParts(ctx, w, src.FileToken, checksum)
}

func (c *Client) completeParts(ctx context.Context, w *AttachmentWrite, token string, checksum uint64) (json.RawMessage, error) {
	return c.fileRequest(ctx, token, http.MethodPost, w.filePath()+"uploads/"+url.PathEscape(w.UploadID)+"/complete/",
		map[string]string{"checksum_crc64nvme": base64.StdEncoding.EncodeToString(binary.BigEndian.AppendUint64(nil, checksum))})
}

func (c *Client) putAttachmentPart(ctx context.Context, rawURL string, r *io.SectionReader) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, rawURL, r)
	if err != nil || req.URL.Host == "" || req.URL.User != nil ||
		(req.URL.Scheme != "https" && (req.URL.Scheme != "http" || !strings.HasPrefix(c.baseURL, "http://"))) {
		return &Error{Class: ErrorClassUpstreamUnavailable, Message: "DS File returned an invalid upload URL"}
	}
	req.ContentLength = r.Size()
	// Presigned part URLs are host-only. Do not send API credentials, cookies,
	// or allow a redirect; also keep the URL out of any diagnostic. A custom
	// transport could add the former or log the latter, so it is not used here.
	client := &http.Client{Timeout: c.httpClient.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return mapTransportError(ctx, ctx.Err())
		}
		return &Error{Class: ErrorClassUpstreamUnavailable, Message: "storage did not confirm the uploaded part"}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &Error{Class: ErrorClassUpstreamUnavailable, Message: fmt.Sprintf("storage did not confirm the uploaded part (HTTP %d)", resp.StatusCode)}
	}
	return nil
}
