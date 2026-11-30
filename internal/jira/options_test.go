package jira

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/timonwong/jiro/internal/apperr"
)

func TestParseFieldEntriesKeepsOrderDuplicatesAndRawText(t *testing.T) {
	t.Parallel()
	entries, err := ParseFieldEntries([]string{
		"customfield_1=Regression",
		"customfield_1= 13205",
		`customfield_2={"id":"1"}`,
		`customfield_3=["A","B"]`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 4 {
		t.Fatalf("entries = %#v", entries)
	}
	if entries[0].Key != "customfield_1" || entries[0].Raw != "Regression" || entries[0].Value != "Regression" {
		t.Fatalf("entry 0 = %#v", entries[0])
	}
	if number, ok := entries[1].Value.(json.Number); !ok || number.String() != "13205" || entries[1].Raw != " 13205" {
		t.Fatalf("entry 1 = %#v", entries[1])
	}
	if !entries[2].Structured() || entries[3].Structured() {
		t.Fatalf("structured = %v %v", entries[2].Structured(), entries[3].Structured())
	}
	if _, err := ParseFieldEntries([]string{"=x"}); apperr.As(err).Kind != apperr.KindInvalidInput {
		t.Fatalf("empty key error = %v", err)
	}
}

func TestFieldEntryStructured(t *testing.T) {
	t.Parallel()
	cases := map[string]bool{
		`{"value":"A"}`:         true,
		`[{"id":"1"}]`:          true,
		`null`:                  true,
		`[]`:                    true,
		`["A",{"id":"1"}]`:      false,
		`"A"`:                   false,
		`5`:                     false,
		`true`:                  false,
		`plain text`:            false,
		`[{"id":"1"},{"id":2}]`: true,
	}
	for raw, want := range cases {
		entries, err := ParseFieldEntries([]string{"customfield_1=" + raw})
		if err != nil {
			t.Fatal(err)
		}
		if got := entries[0].Structured(); got != want {
			t.Errorf("Structured(%s) = %v, want %v", raw, got, want)
		}
	}
}

func TestOptionKindOf(t *testing.T) {
	t.Parallel()
	cases := []struct {
		fieldType, items, custom string
		want                     OptionKind
	}{
		{"option", "", "com.atlassian.jira.plugin.system.customfieldtypes:select", OptionSingle},
		{"option", "", "com.atlassian.jira.plugin.system.customfieldtypes:radiobuttons", OptionSingle},
		{"array", "", "com.atlassian.jira.plugin.system.customfieldtypes:multiselect", OptionMulti},
		{"array", "", "com.atlassian.jira.plugin.system.customfieldtypes:multicheckboxes", OptionMulti},
		{"array", "option", "", OptionMulti},
		{"option-with-child", "", "com.atlassian.jira.plugin.system.customfieldtypes:cascadingselect", OptionNone},
		{"array", "string", "com.atlassian.jira.plugin.system.customfieldtypes:labels", OptionNone},
		{"number", "", "", OptionNone},
	}
	for _, test := range cases {
		if got := OptionKindOf(test.fieldType, test.items, test.custom); got != test.want {
			t.Errorf("OptionKindOf(%q, %q, %q) = %v, want %v", test.fieldType, test.items, test.custom, got, test.want)
		}
	}
}

func TestMatchFieldOption(t *testing.T) {
	t.Parallel()
	options := []FieldOption{
		{ID: "13205", Value: "回归问题未自测出"},
		{ID: "13206", Value: "Design Gap"},
		{ID: "13207", Value: "design gap "},
		{ID: "42", Value: "13205"},
		{ID: "13208", Value: "Config"},
	}
	cases := []struct {
		input      string
		wantID     string
		wantLoose  bool
		wantErrSub string
	}{
		{input: "回归问题未自测出", wantID: "13205"},
		{input: "13206", wantID: "13206"},
		// An exact value wins over an id so an option literally named "13205"
		// stays reachable; the id 13205 is still reachable through its value.
		{input: "13205", wantID: "42"},
		{input: "Design Gap", wantID: "13206"},
		{input: " config ", wantID: "13208", wantLoose: true},
		{input: "DESIGN GAP", wantErrSub: "matches multiple options"},
		{input: "Unknown", wantErrSub: "allowed: "},
	}
	for _, test := range cases {
		match, err := MatchFieldOption(test.input, options)
		if test.wantErrSub != "" {
			if err == nil || apperr.As(err).Kind != apperr.KindInvalidInput || !strings.Contains(err.Error(), test.wantErrSub) {
				t.Errorf("MatchFieldOption(%q) error = %v, want %q", test.input, err, test.wantErrSub)
			}
			continue
		}
		if err != nil || match.Option.ID != test.wantID || match.Loose != test.wantLoose {
			t.Errorf("MatchFieldOption(%q) = %#v, %v; want id=%s loose=%v", test.input, match, err, test.wantID, test.wantLoose)
		}
	}
}

func TestMatchFieldOptionComparesValuesExactlyAndIDsTrimmed(t *testing.T) {
	t.Parallel()
	options := []FieldOption{{ID: "1", Value: " 42 "}, {ID: "2", Value: "42"}, {ID: "13205", Value: "Regression"}}
	if match, err := MatchFieldOption(" 42 ", options); err != nil || match.Option.ID != "1" || match.Loose {
		t.Fatalf("exact value with whitespace = %#v, %v", match, err)
	}
	if match, err := MatchFieldOption(" 13205 ", options); err != nil || match.Option.ID != "13205" || match.Loose {
		t.Fatalf("option ID with surrounding whitespace = %#v, %v", match, err)
	}
}

func TestMatchFieldOptionErrorListsAllowedValues(t *testing.T) {
	t.Parallel()
	_, err := MatchFieldOption("x", []FieldOption{{ID: "1", Value: "A"}, {ID: "2", Value: "B"}})
	if err == nil || !strings.Contains(err.Error(), `allowed: A (1), B (2)`) {
		t.Fatalf("error = %v", err)
	}
}

func TestTransitionScreenFieldsRequestsOneExpandedTransition(t *testing.T) {
	t.Parallel()
	var query string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/rest/api/2/issue/OPS-1/transitions" {
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		query = r.URL.RawQuery
		// Some Jira releases ignore transitionId and return every transition.
		_, _ = w.Write([]byte(`{"transitions":[
			{"id":"11","name":"Start","fields":{"customfield_1":{"name":"Other","schema":{"type":"string"}}}},
			{"id":"41","name":"Ready for QA","fields":{
				"customfield_11610":{"required":false,"name":"DevBugRootCause","schema":{"type":"option","custom":"com.atlassian.jira.plugin.system.customfieldtypes:select"},
					"allowedValues":[{"self":"x","value":"回归问题未自测出","id":"13205","disabled":false}]},
				"customfield_2":{"name":"Tags","schema":{"type":"array","items":"option","custom":"com.atlassian.jira.plugin.system.customfieldtypes:multicheckboxes"},"allowedValues":[]},
				"customfield_3":{"name":"Notes","schema":{"type":"string"}}
			}}
		]}`))
	}))
	defer server.Close()
	client, _ := NewClient(Config{BaseURL: server.URL})
	fields, err := client.TransitionScreenFields(context.Background(), "OPS-1", "41")
	if err != nil {
		t.Fatal(err)
	}
	if query != "expand=transitions.fields&transitionId=41" {
		t.Fatalf("query = %q", query)
	}
	root := fields["customfield_11610"]
	if root.Name != "DevBugRootCause" || root.Kind() != OptionSingle || !root.HasAllowedValues ||
		!reflect.DeepEqual(root.AllowedValues, []FieldOption{{ID: "13205", Value: "回归问题未自测出"}}) {
		t.Fatalf("root cause field = %#v", root)
	}
	if tags := fields["customfield_2"]; tags.Kind() != OptionMulti || !tags.HasAllowedValues || len(tags.AllowedValues) != 0 {
		t.Fatalf("tags field = %#v", tags)
	}
	if notes := fields["customfield_3"]; notes.Kind() != OptionNone || notes.HasAllowedValues {
		t.Fatalf("notes field = %#v", notes)
	}
	if _, found := fields["customfield_1"]; found {
		t.Fatalf("fields from another transition leaked: %#v", fields)
	}
}

func TestTransitionScreenFieldsRejectsMissingTransition(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"transitions":[]}`))
	}))
	defer server.Close()
	client, _ := NewClient(Config{BaseURL: server.URL})
	if _, err := client.TransitionScreenFields(context.Background(), "OPS-1", "41"); apperr.As(err).Kind != apperr.KindAPI {
		t.Fatalf("error = %v", err)
	}
}

func TestListTransitionsStillDecodesWithoutExpandedFields(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			t.Fatalf("query = %q", r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`{"transitions":[{"id":"41","name":"Ready for QA","to":{"id":"3","name":"QA"}}]}`))
	}))
	defer server.Close()
	client, _ := NewClient(Config{BaseURL: server.URL})
	transitions, err := client.ListTransitions(context.Background(), "OPS-1")
	if err != nil || len(transitions) != 1 || transitions[0].ID != "41" {
		t.Fatalf("ListTransitions = %#v, %v", transitions, err)
	}
	encoded, _ := json.Marshal(transitions[0])
	if string(encoded) != `{"id":"41","name":"Ready for QA","to":{"id":"3","name":"QA"}}` {
		t.Fatalf("transition JSON = %s", encoded)
	}
}

func TestEditScreenFieldsDecodesAllowedValues(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rest/api/2/issue/OPS-1/editmeta" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"fields":{"customfield_11610":{"name":"DevBugRootCause","schema":{"type":"option"},"allowedValues":[{"id":"13205","value":"A"}]}}}`))
	}))
	defer server.Close()
	client, _ := NewClient(Config{BaseURL: server.URL})
	fields, err := client.EditScreenFields(context.Background(), "OPS-1")
	if err != nil {
		t.Fatal(err)
	}
	if field := fields["customfield_11610"]; field.Kind() != OptionSingle || len(field.AllowedValues) != 1 || field.AllowedValues[0].ID != "13205" {
		t.Fatalf("field = %#v", field)
	}
}

func TestHTTPErrorKeepsJiraFieldErrors(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"errorMessages":["Workflow failed"],"errors":{"customfield_12406":"PR address is required","customfield_12147":"Root cause is empty"}}`))
	}))
	defer server.Close()
	client, _ := NewClient(Config{BaseURL: server.URL})
	err := client.Transition(context.Background(), "OPS-1", TransitionInput{ID: "41"})
	want := "jira API returned HTTP 400: Workflow failed; customfield_12147: Root cause is empty; customfield_12406: PR address is required"
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v, want %s", err, want)
	}
	got := apperr.As(err).FieldErrors
	wantFields := []apperr.FieldError{
		{ID: "customfield_12147", Message: "Root cause is empty"},
		{ID: "customfield_12406", Message: "PR address is required"},
	}
	if !reflect.DeepEqual(got, wantFields) {
		t.Fatalf("field errors = %#v", got)
	}

	named := NameFieldErrors(err, func(id string) string {
		if id == "customfield_12406" {
			return "Output URL"
		}
		return ""
	})
	wantNamed := "jira API returned HTTP 400: Workflow failed; customfield_12147: Root cause is empty; customfield_12406 (Output URL): PR address is required"
	if named.Error() != wantNamed {
		t.Fatalf("named error = %v", named)
	}
	namedApp := apperr.As(named)
	if namedApp.Kind != apperr.KindAPI || namedApp.StatusCode != http.StatusBadRequest || namedApp.FieldErrors[1].Name != "Output URL" || namedApp.FieldErrors[0].Name != "" {
		t.Fatalf("named apperr = %#v", namedApp)
	}
	var httpErr *HTTPError
	if !errors.As(named, &httpErr) {
		t.Fatal("named error lost its HTTPError cause")
	}
	// The original error is not mutated, so callers may name it differently.
	if err.Error() != want {
		t.Fatalf("original error mutated: %v", err)
	}
}

func TestNameFieldErrorsIgnoresOtherErrors(t *testing.T) {
	t.Parallel()
	plain := apperr.New(apperr.KindInvalidInput, "nope")
	if got := NameFieldErrors(plain, func(string) string { return "X" }); got != plain {
		t.Fatalf("NameFieldErrors changed an unrelated error: %v", got)
	}
	if NameFieldErrors(nil, nil) != nil {
		t.Fatal("NameFieldErrors(nil) != nil")
	}
}
