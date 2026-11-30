package cmd

import (
	"bytes"
	"encoding/json"
	goflag "flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/timonwong/jiro/internal/fieldcache"
	"golang.org/x/tools/txtar"
)

var updateFieldScenarios = goflag.Bool("update-field-scenarios", false, "rewrite want/ sections of testdata/field_coercion archives")

// TestFieldCoercionScenarios runs the CLI end to end against a fake Jira
// described by each archive in testdata/field_coercion:
//
//	args                  one CLI argument per line; --config is prepended
//	cache.json            optional fieldcache.Field list saved locally for the instance
//	<METHOD> <path?query> fake response; an optional first line "status: N"
//	want/exit             process exit code
//	want/requests         every request in order, as "<METHOD> <path?query>"
//	want/body <request>   canonical JSON body of that request
//	want/stdout           stdout with the fake Jira URL replaced by {jira}
//	want/stderr           stderr, likewise
//
// The request list is the performance contract: it shows exactly which
// metadata requests a command made.
func TestFieldCoercionScenarios(t *testing.T) {
	directory := filepath.Join("testdata", "field_coercion")
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	ran := 0
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".txtar" {
			continue
		}
		ran++
		path := filepath.Join(directory, entry.Name())
		t.Run(strings.TrimSuffix(entry.Name(), ".txtar"), func(t *testing.T) {
			runFieldScenario(t, path)
		})
	}
	if ran == 0 {
		t.Fatal("no field coercion scenarios found")
	}
}

type recordedRequest struct {
	line string
	body string
}

func runFieldScenario(t *testing.T, path string) {
	clearCommandEnv(t)
	archive, err := txtar.ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sections := map[string]string{}
	for _, file := range archive.Files {
		sections[file.Name] = string(file.Data)
	}
	args := scenarioLines(sections["args"])
	if len(args) == 0 {
		t.Fatal("archive has no args")
	}

	var mu sync.Mutex
	var requests []recordedRequest
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		line := request.Method + " " + request.URL.Path
		if request.URL.RawQuery != "" {
			line += "?" + request.URL.RawQuery
		}
		raw, _ := io.ReadAll(request.Body)
		mu.Lock()
		requests = append(requests, recordedRequest{line: line, body: canonicalScenarioJSON(t, raw)})
		mu.Unlock()
		response, found := sections[line]
		if !found {
			writer.WriteHeader(http.StatusTeapot)
			_, _ = io.WriteString(writer, `{"errorMessages":["scenario has no response for `+line+`"]}`)
			return
		}
		status := http.StatusOK
		if first, rest, cut := strings.Cut(response, "\n"); strings.HasPrefix(first, "status: ") {
			status, err = strconv.Atoi(strings.TrimPrefix(first, "status: "))
			if err != nil {
				t.Errorf("bad status line %q", first)
			}
			if cut {
				response = rest
			} else {
				response = ""
			}
		}
		writer.WriteHeader(status)
		_, _ = io.WriteString(writer, response)
	}))
	defer server.Close()

	store := fieldcache.New(t.TempDir(), nil)
	if cache, found := sections["cache.json"]; found {
		var fields []fieldcache.Field
		if err := json.Unmarshal([]byte(cache), &fields); err != nil {
			t.Fatal(err)
		}
		snapshot, err := store.NewSnapshot(server.URL, testFieldPrincipal, fields)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Write(snapshot); err != nil {
			t.Fatal(err)
		}
	}

	stdout, stderr := new(bytes.Buffer), new(bytes.Buffer)
	a := &app{stdin: strings.NewReader(""), stdout: stdout, stderr: stderr, fieldStore: store}
	code := a.execute(append([]string{"--config", writeCLIConfig(t, server.URL, false)}, args...))

	got := map[string]string{
		"want/exit":   strconv.Itoa(code) + "\n",
		"want/stdout": strings.ReplaceAll(stdout.String(), server.URL, "{jira}"),
		"want/stderr": strings.ReplaceAll(stderr.String(), server.URL, "{jira}"),
	}
	var lines strings.Builder
	for _, request := range requests {
		lines.WriteString(request.line + "\n")
		if request.body != "" {
			got["want/body "+request.line] = request.body
		}
	}
	got["want/requests"] = lines.String()

	if *updateFieldScenarios {
		writeFieldScenario(t, path, archive, got)
		return
	}
	for name, want := range sections {
		if !strings.HasPrefix(name, "want/") {
			continue
		}
		if got[name] != want {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", name, got[name], want)
		}
	}
	for _, required := range []string{"want/exit", "want/requests"} {
		if _, found := sections[required]; !found {
			t.Errorf("archive is missing %s", required)
		}
	}
	for name := range got {
		if strings.HasPrefix(name, "want/body ") {
			if _, found := sections[name]; !found {
				t.Errorf("unexpected request body %s:\n%s", name, got[name])
			}
		}
	}
	if t.Failed() {
		t.Logf("stdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
	}
}

func scenarioLines(section string) []string {
	var lines []string
	for _, line := range strings.Split(section, "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func canonicalScenarioJSON(t *testing.T, raw []byte) string {
	if len(bytes.TrimSpace(raw)) == 0 {
		return ""
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return string(raw) + "\n"
	}
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded) + "\n"
}

func writeFieldScenario(t *testing.T, path string, archive *txtar.Archive, got map[string]string) {
	t.Helper()
	updated := &txtar.Archive{Comment: archive.Comment}
	for _, file := range archive.Files {
		if !strings.HasPrefix(file.Name, "want/") {
			updated.Files = append(updated.Files, file)
		}
	}
	names := make([]string, 0, len(got))
	for name := range got {
		names = append(names, name)
	}
	order := map[string]int{"want/exit": 0, "want/requests": 1, "want/stdout": 3, "want/stderr": 4}
	sort.SliceStable(names, func(i, j int) bool {
		rank := func(name string) int {
			if value, found := order[name]; found {
				return value
			}
			return 2
		}
		if rank(names[i]) != rank(names[j]) {
			return rank(names[i]) < rank(names[j])
		}
		return names[i] < names[j]
	})
	for _, name := range names {
		updated.Files = append(updated.Files, txtar.File{Name: name, Data: []byte(got[name])})
	}
	if err := os.WriteFile(path, txtar.Format(updated), 0o644); err != nil {
		t.Fatal(fmt.Errorf("update %s: %w", path, err))
	}
}

func TestIssueCloneCoercesExplicitOptionFromCreateScreenWithoutExtraRequests(t *testing.T) {
	clearCommandEnv(t)
	var paths []string
	var created map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		paths = append(paths, request.Method+" "+request.URL.Path)
		switch request.URL.Path {
		case "/rest/api/2/myself":
			writeTestPrincipal(writer)
		case "/rest/api/2/field":
			_, _ = io.WriteString(writer, `[{"id":"customfield_11610","name":"DevBugRootCause","custom":true,"schema":{"type":"option","custom":"com.atlassian.jira.plugin.system.customfieldtypes:select"}}]`)
		case "/rest/api/2/issue/OPS-1":
			_, _ = io.WriteString(writer, `{"id":"1","key":"OPS-1","fields":{"project":{"key":"OPS"},"issuetype":{"id":"10004","name":"Bug"},"summary":"Source"}}`)
		case "/rest/api/2/issue/createmeta/OPS/issuetypes/10004":
			// The option field sits on the second Create metadata page.
			if request.URL.Query().Get("startAt") == "" {
				_, _ = io.WriteString(writer, `{"maxResults":1,"startAt":0,"total":2,"isLast":false,"values":[{"fieldId":"summary","name":"Summary","required":true,"schema":{"type":"string"},"operations":["set"]}]}`)
				return
			}
			_, _ = io.WriteString(writer, `{"maxResults":1,"startAt":1,"total":2,"isLast":true,"values":[{"fieldId":"customfield_11610","name":"DevBugRootCause","schema":{"type":"option","custom":"com.atlassian.jira.plugin.system.customfieldtypes:select"},"operations":["set"],"allowedValues":[{"id":"13205","value":"回归问题未自测出"}]}]}`)
		case "/rest/api/2/issue":
			var payload struct {
				Fields map[string]any `json:"fields"`
			}
			if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			created = payload.Fields
			_, _ = io.WriteString(writer, `{"id":"2","key":"OPS-2"}`)
		default:
			t.Errorf("unexpected %s %s", request.Method, request.URL.Path)
			writer.WriteHeader(http.StatusTeapot)
		}
	}))
	defer server.Close()

	stdout, stderr := new(bytes.Buffer), new(bytes.Buffer)
	a := &app{stdin: strings.NewReader(""), stdout: stdout, stderr: stderr, fieldStore: fieldcache.New(t.TempDir(), nil)}
	code := a.execute([]string{
		"--config", writeCLIConfig(t, server.URL, false), "-ojson", "issue", "clone", "OPS-1", "--no-link",
		"--field", "customfield_11610=回归问题未自测出",
	})
	if code != 0 {
		t.Fatalf("code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	wantPaths := []string{
		"GET /rest/api/2/issue/OPS-1", "GET /rest/api/2/issue/createmeta/OPS/issuetypes/10004",
		"GET /rest/api/2/issue/createmeta/OPS/issuetypes/10004", "GET /rest/api/2/myself", "GET /rest/api/2/field", "GET /rest/api/2/issue/OPS-1", "POST /rest/api/2/issue",
	}
	if strings.Join(paths, "\n") != strings.Join(wantPaths, "\n") {
		t.Fatalf("paths:\n%s\nwant:\n%s", strings.Join(paths, "\n"), strings.Join(wantPaths, "\n"))
	}
	if option, ok := created["customfield_11610"].(map[string]any); !ok || option["id"] != "13205" || len(option) != 1 {
		t.Fatalf("created customfield_11610 = %#v", created["customfield_11610"])
	}
}
