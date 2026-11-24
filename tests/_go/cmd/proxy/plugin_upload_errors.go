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

// TestAdminPluginUploadReadClassification pins the upload owner's distinction
// between operational body-read failures and parser-generated refusals. A clean
// EOF truncation and the multipart header cap belong to the client; a non-EOF
// error from the body reader remains operational even when NextPart reports it.
func TestAdminPluginUploadReadClassification(t *testing.T) {
	headerErr := errors.New("upload header transport failure")
	bodyErr := errors.New("upload body transport failure")
	headerPrefix := "--fixture\r\nContent-Disposition: form-data; name=\"file\"; filename=\"fixture.mvplugin\"\r\n"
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

// TestInstallUploadedPluginHeaderReadErrorIdentity proves the upload owner
// returns the underlying operational cause itself, before HTTP serialization
// loses error identity. Parser-generated refusals remain separately typed.
func TestInstallUploadedPluginHeaderReadErrorIdentity(t *testing.T) {
	headerPrefix := "--fixture\r\nContent-Disposition: form-data; name=\"file\"; filename=\"fixture.mvplugin\"\r\n"
	for _, cause := range []error{errors.New("upload header transport failure"), io.ErrUnexpectedEOF} {
		t.Run(cause.Error(), func(t *testing.T) {
			req := pluginUploadErrorRequest(io.MultiReader(bytes.NewBufferString(headerPrefix), pluginUploadFailReader{err: cause}))
			_, err := installUploadedPlugin(req, pluginDirConfig(t), nil)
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
		})
	}
}
