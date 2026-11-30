package jira

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/timonwong/jiro/internal/apperr"
)

// FieldEntry is one --field key=value flag. Raw keeps the text before JSON
// decoding because option matching must see exactly what the caller typed.
type FieldEntry struct {
	Key   string
	Raw   string
	Value any
}

// Structured reports whether the caller already wrote Jira's wire shape: an
// object, null, or an array made only of objects. Such values are never
// coerced, so the explicit JSON form keeps working unchanged.
func (e FieldEntry) Structured() bool {
	switch value := e.Value.(type) {
	case nil, map[string]any:
		return true
	case []any:
		for _, item := range value {
			if _, ok := item.(map[string]any); !ok {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// ParseFieldEntries parses repeated key=value flags in order, keeping
// duplicates. Values are decoded as JSON first with json.Number preserved,
// falling back to plain strings.
func ParseFieldEntries(values []string) ([]FieldEntry, error) {
	entries := make([]FieldEntry, 0, len(values))
	for _, value := range values {
		key, raw, found := strings.Cut(value, "=")
		key = strings.TrimSpace(key)
		if !found || key == "" {
			return nil, apperr.New(apperr.KindInvalidInput, fmt.Sprintf("field %q must be key=value", value))
		}
		decoded, err := decodeFieldValue(raw)
		if err != nil {
			return nil, err
		}
		entries = append(entries, FieldEntry{Key: key, Raw: raw, Value: decoded})
	}
	return entries, nil
}

// OptionKind classifies fields whose values Jira expects as option objects.
type OptionKind int

const (
	OptionNone OptionKind = iota
	OptionSingle
	OptionMulti
)

// OptionKindOf classifies a field from its Jira schema. Cascading selects
// (option-with-child) are deliberately OptionNone: they need a parent/child
// input syntax jiro does not define.
func OptionKindOf(fieldType, items, schemaCustom string) OptionKind {
	switch fieldType {
	case "option":
		return OptionSingle
	case "array":
		if items == "option" || strings.HasSuffix(schemaCustom, ":multiselect") || strings.HasSuffix(schemaCustom, ":multicheckboxes") {
			return OptionMulti
		}
	}
	return OptionNone
}

// FieldOption is one allowed value of an option field.
type FieldOption struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}

// ScreenField is a field as one Jira screen (transition, edit, or create)
// exposes it, including the allowed values only that screen knows.
type ScreenField struct {
	ID               string
	Name             string
	Type             string
	Items            string
	SchemaCustom     string
	AllowedValues    []FieldOption
	HasAllowedValues bool
}

// Kind classifies the screen field's option shape.
func (f ScreenField) Kind() OptionKind {
	return OptionKindOf(f.Type, f.Items, f.SchemaCustom)
}

type wireScreenField struct {
	Name   string `json:"name"`
	Schema struct {
		Type   string `json:"type"`
		Items  string `json:"items"`
		Custom string `json:"custom"`
	} `json:"schema"`
	AllowedValues *[]wireAllowedValue `json:"allowedValues"`
	Operations    []string            `json:"operations"`
	Required      bool                `json:"required"`
}

type wireAllowedValue struct {
	ID    string `json:"id"`
	Value string `json:"value"`
	Name  string `json:"name"`
}

func normalizeScreenFields(wire map[string]wireScreenField) map[string]ScreenField {
	fields := make(map[string]ScreenField, len(wire))
	for id, field := range wire {
		screen := ScreenField{
			ID: id, Name: field.Name, Type: field.Schema.Type, Items: field.Schema.Items, SchemaCustom: field.Schema.Custom,
		}
		if field.AllowedValues != nil {
			screen.HasAllowedValues = true
			screen.AllowedValues = make([]FieldOption, 0, len(*field.AllowedValues))
			for _, allowed := range *field.AllowedValues {
				value := allowed.Value
				if value == "" {
					value = allowed.Name
				}
				screen.AllowedValues = append(screen.AllowedValues, FieldOption{ID: allowed.ID, Value: value})
			}
		}
		fields[id] = screen
	}
	return fields
}

// TransitionScreenFields returns the fields on one transition's screen. It
// asks Jira for that transition only because the unfiltered expansion carries
// every transition screen's allowed values, which can be large.
func (c *Client) TransitionScreenFields(ctx context.Context, key, transitionID string) (map[string]ScreenField, error) {
	if strings.TrimSpace(key) == "" || strings.TrimSpace(transitionID) == "" {
		return nil, apperr.New(apperr.KindInvalidInput, "issue key and transition ID are required")
	}
	var wire struct {
		Transitions []struct {
			ID     string                     `json:"id"`
			Fields map[string]wireScreenField `json:"fields"`
		} `json:"transitions"`
	}
	query := url.Values{"transitionId": {transitionID}, "expand": {"transitions.fields"}}
	if err := c.do(ctx, http.MethodGet, "rest/api/2/issue/"+url.PathEscape(key)+"/transitions", query, nil, &wire); err != nil {
		return nil, err
	}
	// Jira releases that ignore transitionId return every transition, so the
	// target is always selected by ID here.
	for _, transition := range wire.Transitions {
		if transition.ID == transitionID {
			return normalizeScreenFields(transition.Fields), nil
		}
	}
	return nil, apperr.New(apperr.KindAPI, fmt.Sprintf("Jira did not return transition %s for issue %s", transitionID, key))
}

// EditScreenFields returns the fields on an Issue's Edit screen.
func (c *Client) EditScreenFields(ctx context.Context, key string) (map[string]ScreenField, error) {
	if strings.TrimSpace(key) == "" {
		return nil, apperr.New(apperr.KindInvalidInput, "issue key is required")
	}
	var wire struct {
		Fields map[string]wireScreenField `json:"fields"`
	}
	if err := c.do(ctx, http.MethodGet, "rest/api/2/issue/"+url.PathEscape(key)+"/editmeta", nil, nil, &wire); err != nil {
		return nil, err
	}
	return normalizeScreenFields(wire.Fields), nil
}

// OptionMatch is the option an input resolved to. Loose reports that only the
// whitespace- and case-insensitive comparison matched.
type OptionMatch struct {
	Option FieldOption
	Loose  bool
}

// MatchFieldOption resolves caller input to exactly one allowed option. An
// exact value match is preferred over an ID match, so an option whose value
// happens to be numeric is never mistaken for another option's ID. Values are
// compared as typed because they may carry whitespace; IDs never do.
func MatchFieldOption(input string, options []FieldOption) (OptionMatch, error) {
	for _, option := range options {
		if option.Value == input {
			return OptionMatch{Option: option}, nil
		}
	}
	trimmed := strings.TrimSpace(input)
	for _, option := range options {
		if option.ID != "" && option.ID == trimmed {
			return OptionMatch{Option: option}, nil
		}
	}
	normalized := strings.ToLower(strings.TrimSpace(input))
	matches := make([]FieldOption, 0, 1)
	for _, option := range options {
		if strings.ToLower(strings.TrimSpace(option.Value)) == normalized {
			matches = append(matches, option)
		}
	}
	switch len(matches) {
	case 1:
		return OptionMatch{Option: matches[0], Loose: true}, nil
	case 0:
		return OptionMatch{}, apperr.New(apperr.KindInvalidInput, fmt.Sprintf("option %q is not allowed; allowed: %s", input, describeOptions(options)))
	default:
		return OptionMatch{}, apperr.New(apperr.KindInvalidInput, fmt.Sprintf("option %q matches multiple options: %s", input, describeOptions(matches)))
	}
}

func describeOptions(options []FieldOption) string {
	if len(options) == 0 {
		return "(none)"
	}
	described := make([]string, len(options))
	for i, option := range options {
		described[i] = fmt.Sprintf("%s (%s)", option.Value, option.ID)
	}
	return strings.Join(described, ", ")
}

// fieldErrorsFromBody extracts Jira's per-field errors in stable ID order.
func fieldErrorsFromBody(raw []byte) []apperr.FieldError {
	var payload struct {
		Errors map[string]any `json:"errors"`
	}
	if json.Unmarshal(raw, &payload) != nil || len(payload.Errors) == 0 {
		return nil
	}
	ids := make([]string, 0, len(payload.Errors))
	for id := range payload.Errors {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	fieldErrors := make([]apperr.FieldError, len(ids))
	for i, id := range ids {
		fieldErrors[i] = apperr.FieldError{ID: id, Message: fmt.Sprint(payload.Errors[id])}
	}
	return fieldErrors
}

// NameFieldErrors returns a copy of err whose Jira field errors carry the
// display names name supplies, rewriting the message as "id (name): message".
// Errors without field errors are returned unchanged.
func NameFieldErrors(err error, name func(id string) string) error {
	if err == nil || name == nil {
		return err
	}
	app := apperr.As(err)
	httpErr, ok := app.Cause.(*HTTPError)
	if !ok || len(app.FieldErrors) == 0 {
		return err
	}
	named := make([]apperr.FieldError, len(app.FieldErrors))
	changed := false
	for i, fieldError := range app.FieldErrors {
		named[i] = fieldError
		if named[i].Name == "" {
			named[i].Name = strings.TrimSpace(name(fieldError.ID))
			changed = changed || named[i].Name != ""
		}
	}
	if !changed {
		return err
	}
	namedHTTP := *httpErr
	namedHTTP.Message = jiraErrorText(httpErr.Body, named)
	return &apperr.Error{Kind: app.Kind, Message: namedHTTP.Error(), StatusCode: app.StatusCode, Cause: &namedHTTP, FieldErrors: named}
}
