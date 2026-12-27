package toolsclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const testFileID = "9ef64ddd-08bb-4816-aa37-05c875182234"

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// record is DS File's record of the one-byte file {1} in the named state.
func record(state string) string {
	switch state {
	case "verified":
		return fmt.Sprintf(`{"id":%q,"content_state":"ready","content_verification":"verified","content_size":1,"content_sha256":"%x"}`, testFileID, sha256.Sum256([]byte{1}))
	case "other bytes":
		return fmt.Sprintf(`{"id":%q,"content_state":"ready","content_verification":"verified","content_size":2}`, testFileID)
	default:
		return fmt.Sprintf(`{"id":%q,"content_state":"pending","content_verification":%q}`, testFileID, state)
	}
}

// scripted answers each request with the next body, repeating the last one. An
// empty body is a 502. Methods collects what was sent.
func scripted(bodies ...string) (c *Client, methods *[]string) {
	methods = new([]string)
	return New("http://api", WithHTTPClient(&http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			_, _ = io.Copy(io.Discard, r.Body)
			_ = r.Body.Close()
		}
		*methods = append(*methods, r.Method)
		body := bodies[min(len(*methods), len(bodies))-1]
		status := http.StatusOK
		if body == "" {
			status = http.StatusBadGateway
		}
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})})), methods
}

func oneByte() AttachmentSource {
	return AttachmentSource{Reader: bytes.NewReader([]byte{1}), FileAPI: "http://files", ToolsToken: "tools", FileToken: "files"}
}

// The file's own record decides how an attempt ends, never the upload's reply.
func TestWriteAttachmentFollowsTheRecord(t *testing.T) {
	for name, tc := range map[string]struct {
		fileID string
		states []string
		sent   string
		want   error
	}{
		"published at once":           {"", []string{"waiting", "verified"}, "POST PUT", nil},
		"already published":           {testFileID, []string{"verified"}, "GET", nil},
		"verified after a wait":       {testFileID, []string{"verifying", "verified"}, "GET GET", nil},
		"rejected before, sent again": {testFileID, []string{"failed", "verified"}, "GET PUT", nil},
		"rejected now":                {testFileID, []string{"waiting", "failed"}, "GET PUT", ErrValidation},
		"never arrived":               {testFileID, []string{"waiting"}, "GET PUT GET", ErrUpstreamUnavailable},
		"other bytes published":       {testFileID, []string{"other bytes"}, "GET", ErrUpstreamUnavailable},
		"back to waiting":             {testFileID, []string{"verifying", "waiting"}, "GET GET", ErrUpstreamUnavailable},
		"unknown state":               {testFileID, []string{"verifying", "lost"}, "GET GET", ErrUpstreamUnavailable},
		"poll failed":                 {testFileID, []string{"verifying", ""}, "GET GET", ErrUpstreamUnavailable},
		"prepare failed":              {"", []string{""}, "POST", ErrUpstreamUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bodies := make([]string, len(tc.states))
				for i, state := range tc.states {
					if state != "" {
						bodies[i] = record(state)
					}
				}
				c, sent := scripted(bodies...)
				out, err := c.WriteAttachment(t.Context(), &AttachmentWrite{FileID: tc.fileID, Size: 1}, oneByte())
				if !errors.Is(err, tc.want) || (out != nil) != (tc.want == nil) {
					t.Errorf("result %+v, err %v, want %v", out, err, tc.want)
				}
				if got := strings.Join(*sent, " "); got != tc.sent {
					t.Errorf("sent %s, want %s", got, tc.sent)
				}
			})
		})
	}
}

func TestWriteAttachmentStopsWaitingForVerification(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := scripted(record("verifying"))
		start := time.Now()
		_, err := c.WriteAttachment(t.Context(), &AttachmentWrite{FileID: testFileID, Size: 1}, oneByte())
		if waited := time.Since(start); !errors.Is(err, ErrUpstreamUnavailable) || waited != 2*time.Minute {
			t.Errorf("err %v after %v, want unconfirmed after 2m", err, waited)
		}
	})
}

type brokenFile struct{}

var errBroken = errors.New("disk gone")

func (brokenFile) ReadAt([]byte, int64) (int, error) { return 0, errBroken }

func TestWriteAttachmentRejectsBeforeSending(t *testing.T) {
	c, sent := scripted("")
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	broken := oneByte()
	broken.Reader = brokenFile{}
	for name, tc := range map[string]struct {
		ctx   context.Context
		state *AttachmentWrite
		src   AttachmentSource
		want  error
	}{
		"no state":       {t.Context(), nil, oneByte(), ErrValidation},
		"changed bytes":  {t.Context(), &AttachmentWrite{Size: 1, SHA256: "00"}, oneByte(), ErrValidation},
		"bad file id":    {t.Context(), &AttachmentWrite{Size: 1, FileID: "../x"}, oneByte(), ErrValidation},
		"cancelled":      {cancelled, &AttachmentWrite{Size: 1}, oneByte(), ErrCancelled},
		"reader failure": {t.Context(), &AttachmentWrite{Size: 1}, broken, errBroken},
	} {
		if _, err := c.WriteAttachment(tc.ctx, tc.state, tc.src); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	if len(*sent) != 0 {
		t.Errorf("sent %v, want nothing", *sent)
	}
}

func TestWriteAttachmentReportsBadBaseURLs(t *testing.T) {
	if _, err := New("://bad").WriteAttachment(t.Context(), &AttachmentWrite{Size: 1}, oneByte()); !errors.Is(err, ErrInternal) {
		t.Errorf("tools: %v", err)
	}
	c, _ := scripted(record("waiting"))
	src := oneByte()
	src.FileAPI = "://bad"
	if _, err := c.WriteAttachment(t.Context(), &AttachmentWrite{Size: 1}, src); !errors.Is(err, ErrInternal) {
		t.Errorf("files: %v", err)
	}
}

func TestPutAttachmentSizeAndProgress(t *testing.T) {
	for _, size := range []int64{0, 3} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if n, err := io.Copy(io.Discard, r.Body); err != nil || n != size || r.ContentLength != size {
				t.Errorf("read %d, declared %d, err %v, want %d", n, r.ContentLength, err, size)
			}
			_, _ = io.WriteString(w, "{}")
		}))
		var sent int64
		_, err := New(srv.URL).putAttachment(t.Context(), &AttachmentWrite{FileID: testFileID, Size: size},
			AttachmentSource{Reader: zeroFile{}, OnProgress: func(n int64) { sent = n }})
		srv.Close()
		if err != nil || sent != size {
			t.Errorf("progress %d, err %v, want %d", sent, err, size)
		}
	}
}

func TestReceiptNeedsAReadableRecord(t *testing.T) {
	size := int64(1)
	w := &AttachmentWrite{Size: size, SHA256: "ab"}
	if _, err := w.receipt(json.RawMessage("{"), attachmentRecord{Size: &size, SHA256: "AB"}); !errors.Is(err, ErrUpstreamUnavailable) {
		t.Errorf("err = %v, want unconfirmed", err)
	}
}

func TestUploadPartsRejectsABadPlan(t *testing.T) {
	for name, plan := range map[string]string{
		"start failed":   "",
		"no upload id":   `{"part_size":1}`,
		"missing parts":  `{"upload_id":"u","part_size":1,"parts":[]}`,
		"repeated part":  `{"upload_id":"u","part_size":1,"parts":[{"number":1},{"number":1}]}`,
		"unsafe address": `{"upload_id":"u","part_size":1,"parts":[{"number":1,"url":"ftp://x/1"},{"number":2,"url":"ftp://x/2"}]}`,
	} {
		c, sent := scripted(plan)
		_, err := c.uploadParts(t.Context(), &AttachmentWrite{FileID: testFileID, Size: 2}, AttachmentSource{Reader: zeroFile{}}, 0)
		if !errors.Is(err, ErrUpstreamUnavailable) || len(*sent) != 1 {
			t.Errorf("%s: err %v after %v", name, err, *sent)
		}
	}
}

func TestUploadPartsReportsProgress(t *testing.T) {
	storage := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { _, _ = io.Copy(io.Discard, r.Body) }))
	defer storage.Close()
	c, _ := scripted(fmt.Sprintf(`{"upload_id":"u","part_size":2,"parts":[{"number":1,"url":"%[1]s/1"},{"number":2,"url":"%[1]s/2"}]}`, storage.URL), "{}")
	var progress []int64
	state := &AttachmentWrite{FileID: testFileID, Size: 3}
	_, err := c.uploadParts(t.Context(), state, AttachmentSource{Reader: zeroFile{}, OnProgress: func(n int64) { progress = append(progress, n) }}, 0)
	if err != nil || !state.Completing || !reflect.DeepEqual(progress, []int64{2, 3}) {
		t.Errorf("progress %v, state %+v, err %v", progress, state, err)
	}
}

// A part is never redirected, and its signed URL never reaches an error.
func TestPutAttachmentPartFailures(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		case "/drop":
			panic(http.ErrAbortHandler)
		case "/cancel":
			_, _ = io.Copy(io.Discard, r.Body)
			cancel()
			<-r.Context().Done()
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}))
	defer storage.Close()
	for _, tc := range []struct {
		path string
		want error
	}{{"/redirect", ErrUpstreamUnavailable}, {"/drop", ErrUpstreamUnavailable}, {"/cancel", ErrCancelled}} {
		err := New("http://files").putAttachmentPart(ctx, storage.URL+tc.path+"?secret=hidden", io.NewSectionReader(zeroFile{}, 0, 1))
		if !errors.Is(err, tc.want) || strings.Contains(err.Error(), "hidden") {
			t.Errorf("%s: %v, want %v", tc.path, err, tc.want)
		}
	}
}
