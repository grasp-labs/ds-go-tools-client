package toolsclient

import (
	"errors"
	"slices"
	"testing"
)

func TestPaths(t *testing.T) {
	const id = "0d4b9e21-52c4-4c0e-9a51-3a1f6f0f7c11"
	one := ToolEntry{ToolID: "t", ResourceKey: "path"}
	nested := ToolEntry{ToolID: "report", ResourceKey: "sections.visual"}
	for name, tt := range map[string]struct {
		tool  ToolEntry
		value any
		want  []string
		class ErrorClass
	}{
		"no path":           {tool: ToolEntry{ToolID: "t"}, value: "/files/a"},
		"fixed":             {tool: ToolEntry{ToolID: "exec", Resource: "/work"}, value: "/files/a", want: []string{"/work"}},
		"both declared":     {tool: ToolEntry{ToolID: "t", Resource: "/work", ResourceKey: "path"}, class: ErrorClassInternal},
		"absent":            {tool: one},
		"empty":             {tool: one, value: ""},
		"root":              {tool: one, value: "/", want: []string{"/"}},
		"one":               {tool: one, value: "/files/" + id, want: []string{"/files/" + id}},
		"lists in a list":   {tool: one, value: []any{"/a", []any{"/b", []any{"/c"}}, ""}, want: []string{"/a", "/b", "/c"}},
		"host's own name":   {tool: one, value: "/mnt/x/0D4B9E21-52C4-4C0E-9A51-3A1F6F0F7C11", want: []string{"/mnt/x/0D4B9E21-52C4-4C0E-9A51-3A1F6F0F7C11"}},
		"a number":          {tool: one, value: 7.0, class: ErrorClassValidation},
		"an object":         {tool: one, value: map[string]any{"path": "/a"}, class: ErrorClassValidation},
		"one bad in a list": {tool: one, value: []any{"/a", "/a/../b"}, class: ErrorClassValidation},
		"in objects":        {tool: nested, value: []any{map[string]any{"text": "x"}, map[string]any{"visual": "/files/a"}}, want: []string{"/files/a"}},
		"bad in an object":  {tool: nested, value: []any{map[string]any{"visual": "/files/a/../b"}}, class: ErrorClassValidation},
		"not an object":     {tool: nested, value: []any{"/files/a"}, class: ErrorClassValidation},
	} {
		t.Run(name, func(t *testing.T) {
			property := "path"
			if tt.tool.ResourceKey == nested.ResourceKey {
				property = "sections"
			}
			got, err := tt.tool.Paths(map[string]any{property: tt.value})
			var e *Error
			if errors.As(err, &e) != (tt.class != "") || e != nil && e.Class != tt.class {
				t.Fatalf("err = %v, want class %q", err, tt.class)
			}
			var paths []string
			for _, use := range got {
				if use.Effect != EffectWrite {
					t.Errorf("an unclassified tool %ss %s", use.Effect, use.Path)
				}
				paths = append(paths, use.Path)
			}
			if !slices.Equal(paths, tt.want) {
				t.Errorf("Paths = %q, want %q", paths, tt.want)
			}
		})
	}
}

func TestPathsRead(t *testing.T) {
	write := ToolEntry{ToolID: "write", Effect: EffectWrite, ResourceKey: "path", Reads: []string{"body.source"}}
	send := ToolEntry{ToolID: "send", Effect: EffectWrite, ResourceKey: "to", Reads: []string{"links", "attachments"}}
	cat := ToolEntry{ToolID: "cat", Effect: EffectRead, ResourceKey: "path"}
	for name, tt := range map[string]struct {
		tool  ToolEntry
		input map[string]any
		want  []PathUse
		fails bool
	}{
		"a read": {tool: cat, input: map[string]any{"path": "/files/a"}, want: []PathUse{{"/files/a", EffectRead}}},
		"a source": {
			tool: write, input: map[string]any{"path": "/work/a", "body": map[string]any{"source": "/files/b"}},
			want: []PathUse{{"/work/a", EffectWrite}, {"/files/b", EffectRead}},
		},
		"not a path": {
			tool: write, input: map[string]any{"path": "/kg/nodes", "body": map[string]any{"source": "manual"}},
			want: []PathUse{{"/kg/nodes", EffectWrite}},
		},
		"an object": {
			tool: write, input: map[string]any{"path": "/config/clones", "body": map[string]any{"source": map[string]any{"id": 1.0}}},
			want: []PathUse{{"/config/clones", EffectWrite}},
		},
		"respelled": {tool: write, input: map[string]any{"path": "/work/a", "body": map[string]any{"source": "/files/a/../b"}}, fails: true},
		"spaced":    {tool: write, input: map[string]any{"path": "/work/a", "body": map[string]any{"source": " /files/b"}}, fails: true},
		"several properties": {
			tool: send, input: map[string]any{"to": "/channels/email/a@b.no", "links": []any{"/files/a"}, "attachments": []any{"/files/b"}},
			want: []PathUse{{"/channels/email/a@b.no", EffectWrite}, {"/files/a", EffectRead}, {"/files/b", EffectRead}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := tt.tool.Paths(tt.input)
			if (err != nil) != tt.fails || !slices.Equal(got, tt.want) {
				t.Errorf("Paths = %v, %v, want %v", got, err, tt.want)
			}
		})
	}
}

func TestPlainPath(t *testing.T) {
	for _, path := range []string{
		"/files/a/../b", "/files/./a", "/files//a", " /files/a", "/files/a\n", `/files\a`, "/files/%2e%2e/b", "/files/a%2Fb", "/files/%252e",
		"/files/0D4B9E21-52c4-4c0e-9a51-3a1f6f0f7c11", "/files/0d4b9e2152c44c0e9a513a1f6f0f7c11",
		"/files/{0d4b9e21-52c4-4c0e-9a51-3a1f6f0f7c11}", "/files/urn:uuid:0d4b9e21-52c4-4c0e-9a51-3a1f6f0f7c11",
	} {
		if PlainPath(path) {
			t.Errorf("%q is plain", path)
		}
	}
	for _, path := range []string{"/", "files/a", "/files/a/", "/files/a b.csv", "/channels/email/a@b.no", "/files/50%.csv"} {
		if !PlainPath(path) {
			t.Errorf("%q is not plain", path)
		}
	}
}
