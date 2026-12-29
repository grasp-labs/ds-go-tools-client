package toolsclient

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// PathUse is a path a call names and what the call does to it.
type PathUse struct {
	Path   string
	Effect Effect
}

// Paths are the paths a call with input names: first what it addresses,
// ToolEntry.Resource or the property ToolEntry.ResourceKey names, under the
// tool's Effect; then what it also reads, the properties ToolEntry.Reads names.
// A property holds one path, a list of them, or lists in a list.
//
// Everything that decides on a call decides on all of these. The error is an
// *Error, of class validation when a path is not plain (PlainPath) or the
// ResourceKey property holds something else. Such a call must be refused, never
// decided without the path.
func (e ToolEntry) Paths(input map[string]any) ([]PathUse, error) {
	effect := EffectWrite // also when the tool is unclassified
	if e.Effect == EffectRead {
		effect = EffectRead
	}
	var uses []PathUse
	add := func(effect Effect) func(string) {
		return func(path string) { uses = append(uses, PathUse{Path: path, Effect: effect}) }
	}
	switch {
	case e.Resource != "" && e.ResourceKey != "":
		return nil, &Error{Class: ErrorClassInternal, Message: e.ToolID + " declares both resource and resource_key"}
	case e.Resource != "":
		add(effect)(e.Resource)
	case e.ResourceKey != "":
		if err := (property{name: e.ResourceKey, strict: true}).collect(input, add(effect)); err != nil {
			return nil, err
		}
	}
	for _, name := range e.Reads {
		if err := (property{name: name}).collect(input, add(EffectRead)); err != nil {
			return nil, err
		}
	}
	return uses, nil
}

// property is an input property that names paths. A strict one holds nothing
// else; in another, only a string that begins with "/" is a path.
type property struct {
	name   string
	strict bool
}

func (p property) collect(input map[string]any, add func(string)) error {
	return p.walk(input, strings.Split(p.name, "."), add)
}

func (p property) walk(v any, key []string, add func(string)) error {
	switch v := v.(type) {
	case nil:
		return nil
	case []any:
		for _, item := range v {
			if err := p.walk(item, key, add); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		if len(key) > 0 {
			return p.walk(v[key[0]], key[1:], add)
		}
	case string:
		switch {
		case len(key) > 0:
		case v == "":
			return nil
		case !p.strict && !strings.HasPrefix(strings.TrimSpace(v), "/"):
			return nil
		case !PlainPath(v):
			return &Error{Class: ErrorClassValidation, Message: fmt.Sprintf(
				`%s: %q must be a plain path: no space around it, no empty, . or .. segment, no \ and no percent-encoded ., /, \ or %%, `+
					`and a UUID as lower-case 8-4-4-4-12`, p.name, v)}
		default:
			add(v)
			return nil
		}
	}
	if !p.strict {
		return nil
	}
	return &Error{Class: ErrorClassValidation, Message: fmt.Sprintf("%s: %v is not a path", p.name, v)}
}

var (
	// respelled finds what a service may read as ".", "/" or "\": a "\", or the
	// percent-encoding of one of them or of "%" itself.
	respelled = regexp.MustCompile(`(?i)\\|%(2e|2f|5c|25)`)
	// anyUUID is every spelling github.com/google/uuid parses.
	anyUUID   = regexp.MustCompile(`(?is)^(?:(?:urn:uuid:)?` + dashed + `|.` + dashed + `.|[0-9a-f]{32})$`)
	plainUUID = regexp.MustCompile(`^` + dashed + `$`)
)

const dashed = `[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`

// PlainPath reports whether path can be compared as it is written. One that a
// service would read as another cannot: it would be decided as one resource
// and act on another. Under /mnt a name is the external host's, never an id.
func PlainPath(path string) bool {
	if path != strings.TrimSpace(path) || respelled.MatchString(path) {
		return false
	}
	trimmed := strings.Trim(path, "/")
	if trimmed == "" {
		return true
	}
	segments := strings.Split(trimmed, "/")
	return !slices.ContainsFunc(segments, func(s string) bool {
		return s == "" || s == "." || s == ".." ||
			segments[0] != "mnt" && anyUUID.MatchString(s) && !plainUUID.MatchString(s)
	})
}
