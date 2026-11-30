package jira

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/timonwong/jiro/internal/apperr"
)

const createMetaPath = "/rest/api/2/issue/createmeta/OPS/issuetypes/10001"

// Captured from Jira Server 8.4.0; trimmed to the attributes jiro reads.
const createMetaSinglePage = `{"maxResults":50,"startAt":0,"total":3,"isLast":true,"values":[
{"required":true,"schema":{"type":"string","system":"summary"},"name":"Summary","fieldId":"summary","hasDefaultValue":false,"operations":["set"]},
{"required":false,"schema":{"type":"array","custom":"com.pyxis.greenhopper.jira:gh-sprint","customId":10001},"name":"Sprint","fieldId":"customfield_10001","hasDefaultValue":false,"operations":["set"]},
{"required":false,"schema":{"type":"array","items":"component","system":"components"},"name":"Component/s","fieldId":"components","autoCompleteUrl":"","hasDefaultValue":false,"operations":["add","set","remove"],"allowedValues":[{"self":"https://jira.example/rest/api/2/component/13502","id":"13502","name":"Backend"}]}
]}`

func newCreateMetaClient(t *testing.T, handler func(http.ResponseWriter, *http.Request)) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(handler))
	t.Cleanup(server.Close)
	client, err := NewClient(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestListCreateFieldsDecodesPaginatedValues(t *testing.T) {
	client := newCreateMetaClient(t, func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.Path != createMetaPath {
			t.Fatalf("request = %s %s", request.Method, request.URL.Path)
		}
		_, _ = io.WriteString(writer, createMetaSinglePage)
	})
	fields, err := client.ListCreateFields(context.Background(), "OPS", "10001")
	if err != nil {
		t.Fatal(err)
	}
	want := []CreateField{
		{
			ID: "components", Name: "Component/s", Type: "array", Operations: []string{"add", "set", "remove"},
			Items: "component", AllowedValues: []FieldOption{{ID: "13502", Value: "Backend"}}, HasAllowedValues: true,
		},
		{ID: "customfield_10001", Name: "Sprint", Custom: true, Type: "array", SchemaCustom: "com.pyxis.greenhopper.jira:gh-sprint", Operations: []string{"set"}},
		{ID: "summary", Name: "Summary", Required: true, Type: "string", Operations: []string{"set"}},
	}
	if !reflect.DeepEqual(fields, want) {
		t.Fatalf("fields = %#v, want %#v", fields, want)
	}
}

func TestListCreateFieldsReadsEveryPage(t *testing.T) {
	var startAts []string
	client := newCreateMetaClient(t, func(writer http.ResponseWriter, request *http.Request) {
		startAt := request.URL.Query().Get("startAt")
		startAts = append(startAts, startAt)
		switch startAt {
		case "":
			_, _ = io.WriteString(writer, `{"maxResults":2,"startAt":0,"total":3,"isLast":false,"values":[
{"fieldId":"assignee","name":"Assignee","schema":{"type":"user"},"operations":["set"]},
{"fieldId":"components","name":"Component/s","schema":{"type":"array","items":"component"},"operations":["set"]}]}`)
		case "2":
			_, _ = io.WriteString(writer, `{"maxResults":2,"startAt":2,"total":3,"isLast":true,"values":[
{"fieldId":"summary","name":"Summary","required":true,"schema":{"type":"string"},"operations":["set"]}]}`)
		default:
			t.Fatalf("unexpected startAt %q", startAt)
		}
	})
	fields, err := client.ListCreateFields(context.Background(), "OPS", "10001")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, field := range fields {
		ids = append(ids, field.ID)
	}
	if !reflect.DeepEqual(ids, []string{"assignee", "components", "summary"}) {
		t.Fatalf("ids = %v", ids)
	}
	if !reflect.DeepEqual(startAts, []string{"", "2"}) {
		t.Fatalf("startAt requests = %v", startAts)
	}
}

func TestListCreateFieldsRejectsMalformedPages(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{name: "legacy fields map", body: `{"fields":{"summary":{"name":"Summary"}}}`, want: "missing values"},
		{name: "empty non-final page", body: `{"maxResults":50,"startAt":0,"total":3,"isLast":false,"values":[]}`, want: "pagination"},
		{name: "unmarked empty page at wrong startAt", body: `{"startAt":0,"values":[]}`, want: "did not advance"},
		{name: "unmarked empty page at negative startAt", body: `{"startAt":-1,"values":[]}`, want: "did not advance"},
		{name: "repeated page", body: `{"maxResults":1,"startAt":0,"total":3,"isLast":false,"values":[{"fieldId":"summary","name":"Summary"}]}`, want: "pagination"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			requests := 0
			client := newCreateMetaClient(t, func(writer http.ResponseWriter, request *http.Request) {
				requests++
				if requests > 3 {
					t.Fatalf("pagination did not stop after %d requests", requests)
				}
				body := test.body
				if strings.HasPrefix(test.name, "unmarked empty page") && request.URL.Query().Get("startAt") == "" {
					body = `{"startAt":0,"values":[{"fieldId":"summary","name":"Summary"}]}`
				}
				if test.name == "repeated page" && request.URL.Query().Get("startAt") != "" {
					// Jira echoes the requested startAt but returns the same field again.
					body = strings.Replace(body, `"startAt":0`, `"startAt":`+request.URL.Query().Get("startAt"), 1)
				}
				_, _ = io.WriteString(writer, body)
			})
			_, err := client.ListCreateFields(context.Background(), "OPS", "10001")
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("err = %v, want containing %q", err, test.want)
			}
			if apperr.As(err).Kind != apperr.KindAPI {
				t.Fatalf("err kind = %v, want API", err)
			}
		})
	}
}

func TestListCreateFieldsEndsOnLegitimateFinalPages(t *testing.T) {
	tests := []struct {
		name  string
		pages map[string]string
		want  []string
	}{
		{
			name: "empty page without markers",
			pages: map[string]string{
				"":  `{"startAt":0,"values":[{"fieldId":"summary","name":"Summary"}]}`,
				"1": `{"startAt":1,"values":[]}`,
			},
			want: []string{"summary"},
		},
		{
			name: "final page repeats an earlier field",
			pages: map[string]string{
				"":  `{"startAt":0,"total":2,"isLast":false,"values":[{"fieldId":"summary","name":"Summary"}]}`,
				"1": `{"startAt":1,"total":2,"isLast":true,"values":[{"fieldId":"summary","name":"Summary"}]}`,
			},
			want: []string{"summary"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := newCreateMetaClient(t, func(writer http.ResponseWriter, request *http.Request) {
				body, found := test.pages[request.URL.Query().Get("startAt")]
				if !found {
					t.Fatalf("unexpected startAt %q", request.URL.Query().Get("startAt"))
				}
				_, _ = io.WriteString(writer, body)
			})
			fields, err := client.ListCreateFields(context.Background(), "OPS", "10001")
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, field := range fields {
				ids = append(ids, field.ID)
			}
			if !reflect.DeepEqual(ids, test.want) {
				t.Fatalf("ids = %v, want %v", ids, test.want)
			}
		})
	}
}
