package main

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/LLM-4-People/millivolt/internal/plugins"
)

type pluginUploadFailReader struct{ err error }

func (r pluginUploadFailReader) Read([]byte) (int, error) { return 0, r.err }

func pluginUploadErrorRequest(body io.Reader) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/admin/plugins/install", body)
	req.Header.Set("Content-Type", "multipart/form-data; boundary=fixture")
	return req
}

const (
	pluginUploadFilePartHeader    = "--fixture\r\nContent-Disposition: form-data; name=\"file\"; filename=\"fixture.mvplugin\"\r\n"
	pluginUploadIgnoredPartPrefix = "--fixture\r\nContent-Disposition: form-data; name=\"meta\"\r\n\r\nunconsumed"
)

func pluginUploadIgnoredPartDiscardRequest(cause error) *http.Request {
	return pluginUploadErrorRequest(io.MultiReader(bytes.NewBufferString(pluginUploadIgnoredPartPrefix), pluginUploadFailReader{err: cause}))
}

func pluginUploadFileDiscardRequest(cause error) *http.Request {
	return pluginUploadErrorRequest(io.MultiReader(
		bytes.NewBufferString(pluginUploadFilePartHeader+"\r\n"),
		bytes.NewReader(bytes.Repeat([]byte("x"), pluginFormFileCap+1)),
		pluginUploadFailReader{err: cause},
	))
}

// TestAdminPluginUploadReadClassification pins the upload owner's distinction
// between operational body-read failures and parser-generated refusals. A clean
// EOF truncation and the multipart header cap belong to the client; a non-EOF
// error from the body reader remains operational even when NextPart reports it.
func TestAdminPluginUploadReadClassification(t *testing.T) {
	headerErr := errors.New("upload header transport failure")
	bodyErr := errors.New("upload body transport failure")
	headerPrefix := pluginUploadFilePartHeader
	partPrefix := headerPrefix + "\r\n"
	archive := pluginArchiveBytes(t, "fixture", "0.1.0", "", nil)

	for _, tc := range []struct {
		name     string
		request  func(*testing.T) *http.Request
		want     int
		wantText string
	}{
		{
			name: "operational header error",
			request: func(*testing.T) *http.Request {
				return pluginUploadErrorRequest(io.MultiReader(bytes.NewBufferString(headerPrefix), pluginUploadFailReader{err: headerErr}))
			},
			want:     http.StatusInternalServerError,
			wantText: headerErr.Error(),
		},
		{
			name: "underlying unexpected EOF in header",
			request: func(*testing.T) *http.Request {
				return pluginUploadErrorRequest(io.MultiReader(bytes.NewBufferString(headerPrefix), pluginUploadFailReader{err: io.ErrUnexpectedEOF}))
			},
			want:     http.StatusInternalServerError,
			wantText: io.ErrUnexpectedEOF.Error(),
		},
		{
			name: "malformed header",
			request: func(*testing.T) *http.Request {
				return pluginUploadErrorRequest(strings.NewReader("--fixture\r\nContent-Disposition form-data\r\n\r\n"))
			},
			want:     http.StatusBadRequest,
			wantText: "malformed MIME header",
		},
		{
			name: "clean EOF truncates header",
			request: func(*testing.T) *http.Request {
				return pluginUploadErrorRequest(strings.NewReader("--fixture\r\nContent-Disposition: form-data; name=\"file\""))
			},
			want: http.StatusBadRequest,
		},
		{
			name: "multipart header cap",
			request: func(*testing.T) *http.Request {
				body := "--fixture\r\nX-Large: " + strings.Repeat("x", 10<<20) + "\r\n\r\n"
				return pluginUploadErrorRequest(strings.NewReader(body))
			},
			want:     http.StatusBadRequest,
			wantText: "message too large",
		},
		{
			name: "normal upload",
			request: func(t *testing.T) *http.Request {
				return multipartPluginRequest(t, archive)
			},
			want: http.StatusOK,
		},
		{
			name: "clean EOF omits closing boundary",
			request: func(*testing.T) *http.Request {
				return pluginUploadErrorRequest(bytes.NewReader(append([]byte(partPrefix), archive...)))
			},
			want:     http.StatusBadRequest,
			wantText: io.ErrUnexpectedEOF.Error(),
		},
		{
			name: "operational part body error",
			request: func(*testing.T) *http.Request {
				return pluginUploadErrorRequest(io.MultiReader(bytes.NewBufferString(partPrefix), pluginUploadFailReader{err: bodyErr}))
			},
			want:     http.StatusInternalServerError,
			wantText: bodyErr.Error(),
		},
		{
			name: "underlying unexpected EOF in file body",
			request: func(*testing.T) *http.Request {
				return pluginUploadErrorRequest(io.MultiReader(bytes.NewBufferString(partPrefix), pluginUploadFailReader{err: io.ErrUnexpectedEOF}))
			},
			want:     http.StatusInternalServerError,
			wantText: io.ErrUnexpectedEOF.Error(),
		},
		{
			name: "underlying cap error in file body",
			request: func(*testing.T) *http.Request {
				cause := &http.MaxBytesError{Limit: pluginFormFileCap + 1}
				return pluginUploadErrorRequest(io.MultiReader(bytes.NewBufferString(partPrefix), pluginUploadFailReader{err: cause}))
			},
			want:     http.StatusBadRequest,
			wantText: "request body too large",
		},
		{
			name: "operational ignored-part discard error",
			request: func(*testing.T) *http.Request {
				return pluginUploadIgnoredPartDiscardRequest(bodyErr)
			},
			want:     http.StatusInternalServerError,
			wantText: bodyErr.Error(),
		},
		{
			name: "operational file-part discard error",
			request: func(*testing.T) *http.Request {
				return pluginUploadFileDiscardRequest(bodyErr)
			},
			want:     http.StatusInternalServerError,
			wantText: bodyErr.Error(),
		},
		{
			name: "clean EOF discards ignored part",
			request: func(*testing.T) *http.Request {
				return pluginUploadErrorRequest(strings.NewReader(pluginUploadIgnoredPartPrefix))
			},
			want:     http.StatusBadRequest,
			wantText: io.EOF.Error(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := servePluginMutation(t, handlePluginInstall(pluginDirConfig(t), nil, nil), tc.request(t))
			if rec.Code != tc.want {
				t.Fatalf("upload status = %d, want %d: %s", rec.Code, tc.want, rec.Body.String())
			}
			if tc.wantText != "" && !strings.Contains(rec.Body.String(), tc.wantText) {
				t.Fatalf("upload body = %q, want %q", rec.Body.String(), tc.wantText)
			}
		})
	}
}

func requirePluginUploadOperationalError(t *testing.T, err, cause error) {
	t.Helper()
	if err != cause {
		t.Fatalf("upload error = %T %v, want unwrapped cause %T %v", err, err, cause, cause)
	}
	if got := pluginMutationStatus(err); got != http.StatusInternalServerError {
		t.Fatalf("upload error status = %d, want 500", got)
	}
	var refusal *plugins.RefusalError
	if errors.As(err, &refusal) {
		t.Fatalf("operational upload error carries RefusalError: %v", err)
	}
}

// TestInstallUploadedPluginHeaderReadErrorIdentity proves the upload owner
// returns the underlying operational cause itself, before HTTP serialization
// loses error identity. Parser-generated refusals remain separately typed.
func TestInstallUploadedPluginHeaderReadErrorIdentity(t *testing.T) {
	headerPrefix := pluginUploadFilePartHeader
	for _, cause := range []error{errors.New("upload header transport failure"), io.ErrUnexpectedEOF} {
		t.Run(cause.Error(), func(t *testing.T) {
			req := pluginUploadErrorRequest(io.MultiReader(bytes.NewBufferString(headerPrefix), pluginUploadFailReader{err: cause}))
			_, err := installUploadedPlugin(req, pluginDirConfig(t), nil)
			requirePluginUploadOperationalError(t, err, cause)
		})
	}
}

// TestInstallUploadedPluginFileBodyReadErrorIdentity proves the copy path keeps
// the underlying body cause itself. The same unexpected-EOF sentinel generated
// by multipart for a clean-EOF truncation remains a separate client refusal.
func TestInstallUploadedPluginFileBodyReadErrorIdentity(t *testing.T) {
	bodyErr := errors.New("upload file body transport failure")
	for _, cause := range []error{bodyErr, io.ErrUnexpectedEOF} {
		t.Run(cause.Error(), func(t *testing.T) {
			req := pluginUploadErrorRequest(io.MultiReader(
				bytes.NewBufferString(pluginUploadFilePartHeader+"\r\n"),
				pluginUploadFailReader{err: cause},
			))
			_, err := installUploadedPlugin(req, pluginDirConfig(t), nil)
			requirePluginUploadOperationalError(t, err, cause)
		})
	}
}

// TestInstallUploadedPluginDiscardReadErrorIdentity covers operational causes
// recorded by the upload owner's explicit part closes, including a file part
// whose bounded copy leaves bytes for Close to discard.
func TestInstallUploadedPluginDiscardReadErrorIdentity(t *testing.T) {
	discardErr := errors.New("upload discard transport failure")
	for _, tc := range []struct {
		name    string
		cause   error
		request func(error) *http.Request
	}{
		{
			name:    "ignored part custom error",
			cause:   discardErr,
			request: pluginUploadIgnoredPartDiscardRequest,
		},
		{
			name:    "ignored part unexpected EOF",
			cause:   io.ErrUnexpectedEOF,
			request: pluginUploadIgnoredPartDiscardRequest,
		},
		{
			name:    "file part bounded-copy discard",
			cause:   discardErr,
			request: pluginUploadFileDiscardRequest,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := installUploadedPlugin(tc.request(tc.cause), pluginDirConfig(t), nil)
			requirePluginUploadOperationalError(t, err, tc.cause)
		})
	}
}
