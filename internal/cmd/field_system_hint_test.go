package cmd

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/timonwong/jiro/internal/fieldcache"
)

func TestFieldFlagPointsSystemFieldsAtTheirTypedFlag(t *testing.T) {
	tests := []struct {
		name, key, want string
	}{
		{name: "affects version field ID", key: "versions", want: `use --affects-version`},
		{name: "affects version display name", key: "affects-version-s", want: `use --affects-version`},
		{name: "fix version field ID", key: "fixVersions", want: `use --fix-version`},
		{name: "components field ID", key: "components", want: `use --component`},
		{name: "unknown key keeps alias error", key: "no-such-field", want: `custom field alias "no-such-field" was not found`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clearCommandEnv(t)
			var creates int
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case "/rest/api/2/myself":
					writeTestPrincipal(writer)
				case "/rest/api/2/field":
					_, _ = io.WriteString(writer, `[{"id":"versions","name":"Affects Version/s","custom":false},{"id":"fixVersions","name":"Fix Version/s","custom":false},{"id":"components","name":"Component/s","custom":false}]`)
				case "/rest/api/2/issue":
					creates++
				default:
					t.Fatalf("unexpected %s %s", request.Method, request.URL.Path)
				}
			}))
			defer server.Close()

			stdout, stderr := new(bytes.Buffer), new(bytes.Buffer)
			a := newFieldCacheTestApp(stdout, stderr, fieldcache.New(t.TempDir(), nil))
			code := a.execute([]string{
				"--config", writeCLIConfig(t, server.URL, false), "issue", "add",
				"--project", "OPS", "--type", "Task", "--summary", "Hint", "--field", test.key + "=4.3",
			})
			if code != 2 || creates != 0 || !strings.Contains(stderr.String(), test.want) {
				t.Fatalf("code=%d creates=%d stdout=%s stderr=%s", code, creates, stdout, stderr)
			}
		})
	}
}

func TestFieldFlagPrefersCustomFieldNamedLikeSystemField(t *testing.T) {
	clearCommandEnv(t)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/rest/api/2/myself":
			writeTestPrincipal(writer)
		case "/rest/api/2/field":
			_, _ = io.WriteString(writer, `[{"id":"customfield_10500","name":"Versions","custom":true,"schema":{"type":"string"}}]`)
		case "/rest/api/2/issue":
			body, _ := io.ReadAll(request.Body)
			if !strings.Contains(string(body), `"customfield_10500":"v4.3"`) {
				t.Fatalf("create body = %s", body)
			}
			_, _ = io.WriteString(writer, `{"id":"2","key":"OPS-2"}`)
		default:
			t.Fatalf("unexpected %s %s", request.Method, request.URL.Path)
		}
	}))
	defer server.Close()

	stdout, stderr := new(bytes.Buffer), new(bytes.Buffer)
	a := newFieldCacheTestApp(stdout, stderr, fieldcache.New(t.TempDir(), nil))
	code := a.execute([]string{
		"--config", writeCLIConfig(t, server.URL, false), "issue", "add",
		"--project", "OPS", "--type", "Task", "--summary", "Custom", "--field", "versions=v4.3",
	})
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
}
