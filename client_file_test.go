package toolsclient

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWriteAttachmentRecoversLostRawReceipt(t *testing.T) {
	raw := []byte{0, 0xff, 0x7f}
	const fileID = "9ef64ddd-08bb-4816-aa37-05c875182234"
	final := fmt.Sprintf(`{"id":%q,"content_state":"ready","content_verification":"verified","content_sha256":"%x","content_size":3,"unknown":9007199254740993}`, fileID, sha256.Sum256(raw))
	prepares, writes := 0, 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /tools/write/uploads/":
			prepares++
			if r.Header.Get("Authorization") != "Bearer tools" {
				t.Error("prepare must use tools credentials")
			}
			_, _ = fmt.Fprintf(w, `{"id":%q,"content_state":"pending","content_verification":"waiting"}`, fileID)
		case "PUT /file/" + fileID + "/content/":
			writes++
			got, _ := io.ReadAll(r.Body)
			if !bytes.Equal(got, raw) || r.Header.Get("Content-Type") != "application/octet-stream" || r.Header.Get("Authorization") != "Bearer files" {
				t.Error("content request did not send the original bytes using DS File credentials")
			}
			if r.Header.Get("If-None-Match") != "*" {
				t.Error("attachment PUT must not replace published content")
			}
			w.WriteHeader(http.StatusBadGateway) // DS File committed; reply did not make it through.
		case "GET /file/" + fileID + "/":
			_, _ = fmt.Fprint(w, final)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()
	state := &AttachmentWrite{OperationID: fileID, Size: 3, Request: InvokeRequest{
		ToolUseID: "call", Input: map[string]any{"path": "/files", "body": map[string]any{"attachment": "abc", "file_path": "x"}},
	}}
	out, err := New(api.URL).WriteAttachment(t.Context(), state, AttachmentSource{
		Reader: bytes.NewReader(raw), FileAPI: api.URL, FileToken: "files", ToolsToken: "tools",
	})
	if err != nil {
		t.Fatal(err)
	}
	var receipt struct {
		Data   json.RawMessage `json:"data"`
		Action string          `json:"action"`
	}
	if err := json.Unmarshal([]byte(out.Output), &receipt); err != nil || string(receipt.Data) != final || receipt.Action != "created" {
		t.Fatalf("receipt = %s, error = %v", out.Output, err)
	}
	if prepares != 1 || writes != 1 {
		t.Fatalf("prep=%d write=%d", prepares, writes)
	}
}

type zeroFile struct{}

func (zeroFile) ReadAt(p []byte, _ int64) (int, error) {
	clear(p)
	return len(p), nil
}

func TestWriteAttachmentResumesMissingParts(t *testing.T) {
	const fileID = "9ef64ddd-08bb-4816-aa37-05c875182234"
	const base = "/file/" + fileID + "/"
	const size = rawUploadLimit + 1
	h := sha256.New()
	_, _ = io.Copy(h, io.NewSectionReader(zeroFile{}, 0, size))
	digest := h.Sum(nil)
	prepares, starts, resumes, completes, checks := 0, 0, 0, 0, 0
	var sent []string
	var api *httptest.Server
	api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pending := func(state string) {
			_, _ = fmt.Fprintf(w, `{"id":%q,"content_state":"pending","content_verification":%q}`, fileID, state)
		}
		parts := func(numbers ...int) {
			out := make([]map[string]any, 0, len(numbers))
			for _, n := range numbers {
				out = append(out, map[string]any{"number": n, "url": fmt.Sprintf("%s/part/%d?secret=hidden", api.URL, n)})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"upload_id": "upload", "part_size": rawUploadLimit, "parts": out})
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /tools/write/uploads/":
			prepares++
			pending("waiting")
		case "GET " + base:
			switch {
			case completes == 0:
				pending("waiting")
			case checks == 0:
				checks++
				pending("verifying")
			default:
				_, _ = fmt.Fprintf(w, `{"id":%q,"content_state":"ready","content_verification":"verified","content_sha256":"%x","content_size":%d,"description":"downstream"}`, fileID, digest, size)
			}
		case "POST " + base + "uploads/":
			starts++
			if r.Header.Get("If-None-Match") != "*" {
				t.Error("attachment Start must not replace published content")
			}
			parts(1, 2)
		case "GET " + base + "uploads/upload/":
			resumes++
			parts(2)
		case "PUT /part/1", "PUT /part/2":
			sent = append(sent, r.URL.Path)
			if r.Header.Get("Authorization") != "" {
				t.Error("API credentials reached storage")
			}
			n, err := io.Copy(io.Discard, r.Body)
			if err != nil || n != r.ContentLength || (r.URL.Path == "/part/1" && n != rawUploadLimit) || (r.URL.Path == "/part/2" && n != 1) {
				t.Errorf("bad part length: read %d declared %d, err %v", n, r.ContentLength, err)
			}
			if r.URL.Path == "/part/2" && resumes == 0 {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		case "POST " + base + "uploads/upload/complete/":
			completes++
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body["checksum_crc64nvme"]) != 12 {
				t.Errorf("missing CRC64NVME: %v, %v", body, err)
			}
			w.WriteHeader(http.StatusBadGateway) // The completion reply was lost.
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()
	state := &AttachmentWrite{Size: size}
	source := AttachmentSource{Reader: zeroFile{}, FileAPI: api.URL, ToolsToken: "tools", FileToken: "files"}
	client := New(api.URL)
	if result, err := client.WriteAttachment(t.Context(), state, source); result != nil || err == nil || strings.Contains(err.Error(), "secret=hidden") {
		t.Fatalf("interrupted upload: result %v, err %v", result, err)
	}
	out, err := client.WriteAttachment(t.Context(), state, source)
	if err != nil || !strings.Contains(out.Output, `"description":"downstream"`) {
		t.Fatalf("resume: %v, %v", out, err)
	}
	if prepares != 1 || starts != 1 || resumes != 1 || completes != 1 || checks != 1 || strings.Join(sent, ",") != "/part/1,/part/2,/part/2" {
		t.Fatalf("prepare=%d start=%d resume=%d complete=%d check=%d parts=%v", prepares, starts, resumes, completes, checks, sent)
	}
}

func TestWriteAttachmentRejectsUnboundDestination(t *testing.T) {
	const id = "9ef64ddd-08bb-4816-aa37-05c875182234"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/tools/write/uploads/" {
			t.Errorf("must not upload into a destination without a commitment, got %s %s", r.Method, r.URL.Path)
		}
		_, _ = fmt.Fprintf(w, `{"id":%q,"content_state":"pending"}`, id)
	}))
	defer api.Close()
	state := &AttachmentWrite{Size: 1}
	out, err := New(api.URL).WriteAttachment(t.Context(), state, AttachmentSource{
		Reader: bytes.NewReader([]byte{1}), FileAPI: api.URL, FileToken: "files", ToolsToken: "tools",
	})
	if out != nil || err == nil || state.FileID != "" {
		t.Fatalf("unbound upload: result=%v err=%v file=%s", out, err, state.FileID)
	}
}

func TestRetryAfterLostCompleteDoesNotReopenUpload(t *testing.T) {
	const id = "9ef64ddd-08bb-4816-aa37-05c875182234"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/file/"+id+"/uploads/prior/complete/" {
			t.Errorf("retry must only complete the existing upload, got %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = fmt.Fprintf(w, `{"id":%q,"content_state":"pending","content_verification":"verifying"}`, id)
	}))
	defer api.Close()
	state := &AttachmentWrite{FileID: id, UploadID: "prior", Size: rawUploadLimit + 1, Completing: true}
	record, err := New(api.URL).uploadParts(t.Context(), state, AttachmentSource{FileToken: "files"}, 0)
	if err != nil || !bytes.Contains(record, []byte(`"verifying"`)) {
		t.Fatalf("complete retry: record=%s err=%v", record, err)
	}
}

func TestAttachmentRetryClearsClosedMultipartAttempt(t *testing.T) {
	const id = "9ef64ddd-08bb-4816-aa37-05c875182234"
	const base = "/file/" + id + "/"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET " + base:
			_, _ = fmt.Fprintf(w, `{"id":%q,"content_state":"pending","content_verification":"waiting"}`, id)
		case "POST " + base + "uploads/prior/complete/":
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer api.Close()
	state := &AttachmentWrite{FileID: id, UploadID: "prior", Size: rawUploadLimit + 1, Completing: true}
	out, err := New(api.URL).WriteAttachment(t.Context(), state, AttachmentSource{Reader: zeroFile{}, FileAPI: api.URL, FileToken: "files"})
	if err == nil || out != nil || state.UploadID != "" || state.Completing || state.FileID != id {
		t.Fatalf("closed attempt: result=%v err=%v state=%+v", out, err, state)
	}
}

func TestWriteAttachmentDoesNotTreatReadyAloneAsSuccess(t *testing.T) {
	const id = "9ef64ddd-08bb-4816-aa37-05c875182234"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unconfirmed ready state must not restart upload, got %s", r.Method)
		}
		_, _ = fmt.Fprintf(w, `{"id":%q,"content_state":"ready","content_size":1}`, id)
	}))
	defer api.Close()
	state := &AttachmentWrite{FileID: id, Size: 1}
	out, err := New(api.URL).WriteAttachment(t.Context(), state, AttachmentSource{
		Reader: bytes.NewReader([]byte{1}), FileAPI: api.URL, FileToken: "files",
	})
	var te *Error
	if out != nil || !errors.As(err, &te) || te.Class != ErrorClassUpstreamUnavailable {
		t.Fatalf("unverified upload: %v, %v", out, err)
	}
}
