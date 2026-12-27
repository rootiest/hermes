// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package manifest

import (
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
)

func TestDocsManifestFields(t *testing.T) {
	b, err := os.ReadFile("../../docs/manifest.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)

	fields := map[string]string{}
	seen := map[reflect.Type]bool{}
	var walk func(reflect.Type)
	walk = func(rt reflect.Type) {
		for rt.Kind() == reflect.Ptr || rt.Kind() == reflect.Slice || rt.Kind() == reflect.Array {
			rt = rt.Elem()
		}
		if rt.Kind() == reflect.Map {
			walk(rt.Key())
			walk(rt.Elem())
			return
		}
		if rt.Kind() != reflect.Struct || seen[rt] {
			return
		}
		seen[rt] = true
		for i := range rt.NumField() {
			f := rt.Field(i)
			if tag := f.Tag.Get("yaml"); tag != "" && tag != "-" {
				if name, _, _ := strings.Cut(tag, ","); name != "" {
					if _, ok := fields[name]; !ok {
						fields[name] = rt.Name() + "." + f.Name
					}
				}
			}
			walk(f.Type)
		}
	}
	walk(reflect.TypeOf(Manifest{}))

	var names []string
	for name := range fields {
		names = append(names, name)
	}
	sort.Strings(names)

	// the name as a word of its own in inline code: `path`, or in `{path, ro: true}`
	code := strings.Join(regexp.MustCompile("`[^`\n]+`").FindAllString(doc, -1), "\n")
	for _, name := range names {
		if !regexp.MustCompile(`(^|[^\w-])` + regexp.QuoteMeta(name) + `($|[^\w-])`).MatchString(code) {
			t.Errorf("docs/manifest.md does not mention `%s` (%s)", name, fields[name])
		}
	}
}
