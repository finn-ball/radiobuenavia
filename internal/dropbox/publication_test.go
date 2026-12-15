package dropbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func testResponse(req *http.Request, code int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

func testExport(t *testing.T, prefixBytes int) string {
	t.Helper()
	data := []byte("programme data")
	if prefixBytes > 0 {
		data = append(bytes.Repeat([]byte{'x'}, prefixBytes), data...)
	}
	path := filepath.Join(t.TempDir(), "export.mp3")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestFileContentHash(t *testing.T) {
	for _, test := range []struct {
		prefixBytes int
		want        string
	}{
		{0, "67b726e7a1b2001b43f62feca316dabcbf9e4a13878199e70a099ddaf7e4806a"},
		{4 * 1024 * 1024, "20ce8b1d11be9a220b4f17801bf809e2e4e49fde0368e93a832c4f944d90843c"},
	} {
		got, err := fileContentHash(testExport(t, test.prefixBytes))
		if err != nil || got != test.want {
			t.Errorf("prefix bytes=%d hash %q, error %v", test.prefixBytes, got, err)
		}
	}
}

func TestConfirmLostUploadReply(t *testing.T) {
	for _, test := range []struct {
		name    string
		large   bool
		cancel  bool
		wantOps []string
	}{
		{"small reply lost", false, false, []string{"/2/files/upload", "/2/files/get_metadata"}},
		{"session reply lost", true, false, []string{"/2/files/upload_session/start", "/2/files/upload_session/finish", "/2/files/get_metadata"}},
		{"canceled commit", false, true, []string{"/2/files/upload", "/2/files/get_metadata"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			prefixBytes := 0
			if test.large {
				prefixBytes = chunkSize
			}
			local := testExport(t, prefixBytes)
			hash, err := fileContentHash(local)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var ops []string
			c := &Client{client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				ops = append(ops, req.URL.Path)
				switch req.URL.Path {
				case "/2/files/upload_session/start":
					return testResponse(req, http.StatusOK, `{"session_id":"upload"}`)
				case "/2/files/upload", "/2/files/upload_session/finish":
					arg := req.Header.Get("Dropbox-API-Arg")
					for _, field := range []string{`"mode":"add"`, `"autorename":false`, `"path":"/staged/show.mp3"`} {
						if !strings.Contains(arg, field) {
							t.Errorf("missing %s in upload arguments %s", field, arg)
						}
					}
					if test.cancel {
						cancel()
						return nil, ctx.Err()
					}
					return nil, io.ErrUnexpectedEOF
				case "/2/files/get_metadata":
					if err := req.Context().Err(); err != nil {
						t.Fatal(err)
					}
					if test.cancel {
						if _, ok := req.Context().Deadline(); !ok {
							t.Fatal("reconciliation has no deadline after cancellation")
						}
					}
					body, err := io.ReadAll(req.Body)
					if err != nil || string(body) != `{"path":"/staged/show.mp3"}` {
						t.Fatalf("unexpected get_metadata request: %s, %v", body, err)
					}
					return testResponse(req, http.StatusOK, `{".tag":"file","content_hash":"`+hash+`"}`)
				default:
					t.Fatalf("unexpected %s", req.URL.Path)
					return nil, nil
				}
			})}}
			p := c.PreparePublication(local, "show.mp3", "/staged", "/archive")
			if err := p.Stage(ctx); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(ops, test.wantOps) {
				t.Fatalf("operations: %v want %v", ops, test.wantOps)
			}
		})
	}
}

func TestConfirmPublicationDestination(t *testing.T) {
	for _, test := range []struct {
		name       string
		archive    bool
		writeCode  int
		lookupCode int
		lookupBody string
		wantCode   int
		wantErr    string
	}{
		{"resume staged file", false, http.StatusConflict, http.StatusOK, "matching", 0, ""},
		{"confirm copied archive", true, http.StatusBadGateway, http.StatusOK, "matching", 0, ""},
		{"unrelated staged file", false, http.StatusConflict, http.StatusOK, `{".tag":"file","content_hash":"other"}`, 0, "contains different audio"},
		{"unrelated archive", true, http.StatusConflict, http.StatusOK, `{".tag":"file","content_hash":"other"}`, 0, "contains different audio"},
		{"missing destination leaves retryable write error", false, http.StatusBadGateway, http.StatusConflict, `{"error":{".tag":"path","path":{".tag":"not_found"}}}`, http.StatusBadGateway, "502"},
		{"lookup rate limit", true, http.StatusConflict, http.StatusTooManyRequests, "", http.StatusTooManyRequests, "429"},
		{"lookup permission failure", false, http.StatusBadGateway, http.StatusForbidden, "", http.StatusForbidden, "403"},
		{"lookup other conflict", false, http.StatusBadGateway, http.StatusConflict, `{"error":{".tag":"path","path":{".tag":"restricted_content"}}}`, http.StatusConflict, "restricted_content"},
		{"folder", false, http.StatusConflict, http.StatusOK, `{".tag":"folder"}`, 0, "no verifiable file"},
		{"missing hash", true, http.StatusConflict, http.StatusOK, `{".tag":"file"}`, 0, "no verifiable file"},
	} {
		t.Run(test.name, func(t *testing.T) {
			local := testExport(t, 0)
			path := "/staged/show.mp3"
			if test.archive {
				path = "/archive/show.mp3"
			}
			lookupBody := test.lookupBody
			if lookupBody == "matching" {
				hash, err := fileContentHash(local)
				if err != nil {
					t.Fatal(err)
				}
				lookupBody = `{".tag":"file","content_hash":"` + hash + `"}`
			}
			c := &Client{client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/2/files/upload", "/2/files/copy_v2":
					return testResponse(req, test.writeCode, "write failed")
				case "/2/files/get_metadata":
					var arg struct{ Path string }
					if err := json.NewDecoder(req.Body).Decode(&arg); err != nil || arg.Path != path {
						t.Fatalf("lookup path %q, error %v", arg.Path, err)
					}
					return testResponse(req, test.lookupCode, lookupBody)
				default:
					t.Fatalf("unexpected %s", req.URL.Path)
					return nil, nil
				}
			})}}
			p := c.PreparePublication(local, "show.mp3", "/staged", "/archive")
			operation := p.Stage
			if test.archive {
				operation = p.Archive
			}
			err := operation(t.Context())
			if test.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("got %v, want %q", err, test.wantErr)
			}
			var apiErr *APIError
			if test.wantCode != 0 && (!errors.As(err, &apiErr) || apiErr.StatusCode != test.wantCode) {
				t.Fatalf("got %v, want API error %d", err, test.wantCode)
			}
		})
	}
}

func TestListFilesToProcessMatchesArchiveCaseInsensitively(t *testing.T) {
	c := &Client{client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var arg struct{ Path string }
		if err := json.NewDecoder(req.Body).Decode(&arg); err != nil {
			t.Fatal(err)
		}
		switch arg.Path {
		case "/input":
			return testResponse(req, http.StatusOK, `{"entries":[{".tag":"file","name":"Show.MP3","path_lower":"/input/show.mp3","client_modified":"2026-03-18T00:00:00Z"}]}`)
		case "/archive":
			return testResponse(req, http.StatusOK, `{"entries":[{".tag":"file","name":"show - radio buena vida 18.03.26.mp3"}]}`)
		default:
			t.Fatalf("unexpected list path %s", arg.Path)
			return nil, nil
		}
	})}}
	files, err := c.ListFilesToProcess("/input", "/archive")
	if err != nil || len(files) != 0 {
		t.Fatalf("queued archived file: %v, %v", files, err)
	}
}
