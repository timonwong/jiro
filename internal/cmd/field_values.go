package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/timonwong/jiro/internal/apperr"
	"github.com/timonwong/jiro/internal/config"
	"github.com/timonwong/jiro/internal/jira"
	"github.com/timonwong/jiro/internal/output"
)

// fieldPlan is one command's --field input with keys resolved to Jira field
// IDs. Option Value Coercion happens in apply, once the caller has decided
// whether a screen's metadata is worth one request.
type fieldPlan struct {
	groups []fieldGroup
	// known holds field schemas obtained without a dedicated request: the
	// alias-resolution snapshot, or any local snapshot of this instance.
	known map[string]jira.Field
}

type fieldGroup struct {
	id      string
	entries []jira.FieldEntry
}

type screenFetcher func(context.Context) (map[string]jira.ScreenField, error)

// fieldScreen is the screen metadata apply coerces against. loaded is false
// when no screen was requested or the request failed.
type fieldScreen struct {
	fields map[string]jira.ScreenField
	loaded bool
}

func (a *app) planFields(ctx context.Context, client *jira.Client, settings config.Settings, values []string) (*fieldPlan, error) {
	entries, err := jira.ParseFieldEntries(values)
	if err != nil {
		return nil, err
	}
	plan := &fieldPlan{known: map[string]jira.Field{}}
	if len(entries) == 0 {
		return plan, nil
	}
	keys := make([]string, len(entries))
	for i, entry := range entries {
		keys[i] = entry.Key
	}
	ids, fields, err := a.resolveFieldKeys(ctx, client, settings, keys)
	if err != nil {
		return nil, err
	}
	index := map[string]int{}
	needsTypes := false
	for i, entry := range entries {
		id := ids[i]
		position, found := index[id]
		if !found {
			position = len(plan.groups)
			index[id] = position
			plan.groups = append(plan.groups, fieldGroup{id: id})
		}
		plan.groups[position].entries = append(plan.groups[position].entries, entry)
		// A repeated key needs its type too: a single-option field may be set
		// only once even when every value is already structured.
		needsTypes = needsTypes || !entry.Structured() || found
	}
	if fields == nil && needsTypes {
		// Field types are instance-wide, so any local snapshot answers them
		// without the /myself and /field round trips a fresh load would cost.
		if snapshot, _, readErr := a.fieldStore.ReadInstance(settings.Host); readErr == nil {
			fields = metadataFromSnapshot(snapshot, "", false).fields
		}
	}
	for _, field := range fields {
		plan.known[field.ID] = field
	}
	return plan, nil
}

// resolveFieldKeys maps each --field key to a Jira field ID, loading the Field
// Metadata Snapshot only when an alias is present. It returns the loaded field
// definitions, or nil when every key was already a Custom Field ID.
func (a *app) resolveFieldKeys(ctx context.Context, client *jira.Client, settings config.Settings, keys []string) ([]string, []jira.Field, error) {
	needsMetadata := false
	for _, key := range keys {
		if !directCustomFieldID.MatchString(key) {
			needsMetadata = true
			break
		}
	}
	if !needsMetadata {
		return keys, nil, nil
	}
	metadata, err := a.loadFieldMetadata(ctx, client, settings)
	if err != nil {
		return nil, nil, err
	}
	resolve := func(fields []jira.Field) ([]string, error) {
		ids := make([]string, len(keys))
		for i, key := range keys {
			id, err := jira.ResolveCustomField(key, fields)
			if err != nil {
				return nil, withSystemFieldHint(key, err)
			}
			ids[i] = id
		}
		return ids, nil
	}
	ids, resolutionErr := resolve(metadata.fields)
	if resolutionErr == nil || metadata.refreshAttempted {
		return ids, metadata.fields, resolutionErr
	}
	refreshed, cacheErr, refreshErr := a.fetchFieldMetadata(ctx, client, settings, metadata.principal)
	if refreshErr != nil {
		return nil, nil, apperr.New(apperr.KindInvalidInput, fmt.Sprintf("%v; live custom field refresh failed: %v", resolutionErr, refreshErr))
	}
	if cacheErr != nil {
		a.addFieldCacheWriteWarning(refreshed.path, cacheErr)
	}
	ids, err = resolve(refreshed.fields)
	return ids, refreshed.fields, err
}

// systemFieldFlags maps the IDs and display-name aliases of Jira system fields
// to the typed flag that writes them. --field addresses Custom Fields only, so
// without this a system field key fails as an unknown alias. Every flag listed
// must exist on issue add, update, and clone.
var systemFieldFlags = map[string]string{
	"versions": "affects-version", "affects-version": "affects-version", "affects-versions": "affects-version", "affects-version-s": "affects-version",
	"fixversions": "fix-version", "fix-version": "fix-version", "fix-versions": "fix-version", "fix-version-s": "fix-version",
	"components": "component", "component": "component", "component-s": "component",
	"labels": "label", "label": "label",
	"summary": "summary", "description": "description", "priority": "priority", "assignee": "assignee",
}

// withSystemFieldHint is applied only after alias resolution failed, so a
// Custom Field whose name collides with a system field still resolves.
func withSystemFieldHint(key string, err error) error {
	flag, found := systemFieldFlags[jira.Slug(key)]
	if !found || !errors.Is(err, jira.ErrCustomFieldNotFound) {
		return err
	}
	return apperr.New(apperr.KindInvalidInput, fmt.Sprintf("%v; %q is a Jira system field, use --%s instead of --field", err, key, flag))
}

// needsScreen reports whether some value may be an option that only screen
// metadata can resolve. Values already in Jira's wire shape, and fields known
// locally not to be options, never cost a request.
func (p *fieldPlan) needsScreen() bool {
	for _, group := range p.groups {
		unstructured := false
		for _, entry := range group.entries {
			unstructured = unstructured || !entry.Structured()
		}
		if !unstructured {
			continue
		}
		field, known := p.known[group.id]
		if !known {
			return true
		}
		if kind, certain := localOptionKind(field); !certain || kind != jira.OptionNone {
			return true
		}
	}
	return false
}

// loadScreen fetches screen metadata only when needsScreen. A failed request
// degrades to coercion from local types instead of failing the command; Jira
// still validates the final write.
func (p *fieldPlan) loadScreen(ctx context.Context, fetch screenFetcher) (fieldScreen, error) {
	if !p.needsScreen() {
		return fieldScreen{}, nil
	}
	fields, err := fetch(ctx)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fieldScreen{}, ctxErr
		}
		return fieldScreen{}, nil
	}
	return fieldScreen{fields: fields, loaded: true}, nil
}

// apply builds the Jira fields map. Option fields are coerced; every other
// field keeps the pre-coercion behavior, where a repeated key's last value
// wins.
func (p *fieldPlan) apply(screen fieldScreen) (map[string]any, []output.Warning, error) {
	resolved := make(map[string]any, len(p.groups))
	var warnings []output.Warning
	for _, group := range p.groups {
		value, groupWarnings, err := p.applyGroup(group, screen)
		if err != nil {
			return nil, nil, err
		}
		resolved[group.id] = value
		warnings = append(warnings, groupWarnings...)
	}
	return resolved, warnings, nil
}

func (p *fieldPlan) applyGroup(group fieldGroup, screen fieldScreen) (any, []output.Warning, error) {
	last := group.entries[len(group.entries)-1].Value
	screenField, onScreen := screen.fields[group.id]
	if screen.loaded && !onScreen {
		return last, nil, nil
	}
	kind := jira.OptionNone
	if onScreen {
		kind = screenField.Kind()
	} else if field, known := p.known[group.id]; known {
		kind, _ = localOptionKind(field)
	}
	coercer := optionCoercer{label: p.label(group.id, screen), field: screenField, onScreen: onScreen}
	switch kind {
	case jira.OptionSingle:
		if len(group.entries) > 1 {
			return nil, nil, apperr.New(apperr.KindInvalidInput,
				fmt.Sprintf("%s accepts one option but --field set it %d times", coercer.label, len(group.entries)))
		}
		text, scalar := entryText(group.entries[0])
		if !scalar {
			return last, nil, nil
		}
		value, err := coercer.coerce(text)
		return value, coercer.warnings, err
	case jira.OptionMulti:
		if len(group.entries) == 1 && group.entries[0].Structured() {
			return last, nil, nil
		}
		values := make([]any, 0, len(group.entries))
		for _, entry := range group.entries {
			array, isArray := entry.Value.([]any)
			if !isArray {
				if entry.Value == nil {
					continue
				}
				if _, object := entry.Value.(map[string]any); object {
					values = append(values, entry.Value)
					continue
				}
				text, _ := entryText(entry)
				value, err := coercer.coerce(text)
				if err != nil {
					return nil, nil, err
				}
				values = append(values, value)
				continue
			}
			for _, item := range array {
				if item == nil {
					continue
				}
				if _, object := item.(map[string]any); object {
					values = append(values, item)
					continue
				}
				text, scalar := scalarText(item)
				if !scalar {
					values = append(values, item)
					continue
				}
				value, err := coercer.coerce(text)
				if err != nil {
					return nil, nil, err
				}
				values = append(values, value)
			}
		}
		return values, coercer.warnings, nil
	default:
		return last, nil, nil
	}
}

// fieldName returns a display name already known locally, without a request.
func (p *fieldPlan) fieldName(id string, screen fieldScreen) string {
	if field, found := screen.fields[id]; found && field.Name != "" {
		return field.Name
	}
	if p != nil {
		if field, found := p.known[id]; found {
			return field.Name
		}
	}
	return ""
}

func (p *fieldPlan) label(id string, screen fieldScreen) string {
	if name := p.fieldName(id, screen); name != "" {
		return id + " (" + name + ")"
	}
	return id
}

// nameErrors adds locally known display names to Jira's per-field errors.
func (p *fieldPlan) nameErrors(err error, screen fieldScreen) error {
	return jira.NameFieldErrors(err, func(id string) string { return p.fieldName(id, screen) })
}

type optionCoercer struct {
	label    string
	field    jira.ScreenField
	onScreen bool
	warnings []output.Warning
}

// coerce turns one option input into Jira's option object. Without allowed
// values it guesses the shape: digits are an option ID, anything else a value.
func (c *optionCoercer) coerce(text string) (any, error) {
	if !c.onScreen || !c.field.HasAllowedValues {
		if id := strings.TrimSpace(text); numericJiraID.MatchString(id) {
			return map[string]string{"id": id}, nil
		}
		return map[string]string{"value": text}, nil
	}
	match, err := jira.MatchFieldOption(text, c.field.AllowedValues)
	if err != nil {
		return nil, apperr.New(apperr.KindInvalidInput, c.label+": "+err.Error())
	}
	if match.Loose {
		c.warnings = append(c.warnings, output.Warning{
			Code:    "option_value_normalized",
			Message: fmt.Sprintf("matched %q to option %q for %s", text, match.Option.Value, c.label),
			Details: map[string]any{"field": c.field.ID, "input": text, "option": match.Option},
		})
	}
	return map[string]string{"id": match.Option.ID}, nil
}

// localOptionKind classifies a field from a Field Metadata Snapshot. The
// snapshot does not record an array's item type, so an array of an
// unrecognized custom type is uncertain: it may hold options.
func localOptionKind(field jira.Field) (jira.OptionKind, bool) {
	kind := jira.OptionKindOf(field.Type, "", field.SchemaCustom)
	return kind, kind != jira.OptionNone || field.Type != "array"
}

// entryText is the option input for a top-level --field value. Numbers and
// booleans use the text as typed, because JSON decoding drops whitespace that
// an option value may contain; a JSON string uses its decoded content.
func entryText(entry jira.FieldEntry) (string, bool) {
	switch value := entry.Value.(type) {
	case string:
		return value, true
	case json.Number, bool:
		return entry.Raw, true
	default:
		return "", false
	}
}

func scalarText(value any) (string, bool) {
	switch typed := value.(type) {
	case string:
		return typed, true
	case fmt.Stringer:
		return typed.String(), true
	case bool:
		return strconv.FormatBool(typed), true
	default:
		return "", false
	}
}

func (a *app) addWarnings(warnings []output.Warning) {
	for _, warning := range warnings {
		a.addWarning(warning)
	}
}

func screenFromCreateFields(fields []jira.CreateField) fieldScreen {
	screen := fieldScreen{fields: make(map[string]jira.ScreenField, len(fields)), loaded: true}
	for _, field := range fields {
		screen.fields[field.ID] = jira.ScreenField{
			ID: field.ID, Name: field.Name, Type: field.Type, Items: field.Items, SchemaCustom: field.SchemaCustom,
			AllowedValues: field.AllowedValues, HasAllowedValues: field.HasAllowedValues,
		}
	}
	return screen
}
