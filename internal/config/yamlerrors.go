package config

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// yaml.v3 reports a wrongly typed or misspelled key in Go's terms: "field
// duraton not found in type config.ExperimentFault". These rewrite such
// errors in the file's: where the key is, what it should be, what was meant.
var (
	unknownKey   = regexp.MustCompile(`^line (\d+): field (.+) not found in type (\S+)$`)
	duplicateKey = regexp.MustCompile(`^line (\d+): field (.+) already set in type (\S+)$`)
	wrongType    = regexp.MustCompile("^line (\\d+): cannot unmarshal (!!\\w+)(?: `(.*)`)? into (.+)$")
)

// section is where a struct sits in the file and the keys it takes.
type section struct {
	where string // e.g. experiments[].faults[], or "the top level"
	keys  []string
}

// sections maps each struct type under root to where it sits in the file.
func sections(root reflect.Type, rootWhere string) map[string]section {
	out := map[string]section{}
	var walk func(t reflect.Type, where string)
	walk = func(t reflect.Type, where string) {
		for t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct {
			return
		}
		if _, seen := out[t.String()]; seen {
			return
		}
		s := section{where: where}
		out[t.String()] = s // before the fields, so a cycle stops here
		var fields func(t reflect.Type)
		fields = func(t reflect.Type) {
			for i := range t.NumField() {
				f := t.Field(i)
				tag := f.Tag.Get("yaml")
				name, opts, _ := strings.Cut(tag, ",")
				if name == "-" {
					continue
				}
				if strings.Contains(opts, "inline") {
					fields(f.Type)
					continue
				}
				if !f.IsExported() {
					continue
				}
				if name == "" {
					name = strings.ToLower(f.Name)
				}
				s.keys = append(s.keys, name)
				child := name
				if where != "" && !strings.HasPrefix(where, "the ") {
					child = where + "." + name
				}
				ft := f.Type
				for ft.Kind() == reflect.Pointer {
					ft = ft.Elem()
				}
				if ft.Kind() == reflect.Slice {
					walk(ft.Elem(), child+"[]")
				} else {
					walk(ft, child)
				}
			}
		}
		fields(t)
		out[t.String()] = s
	}
	walk(root, rootWhere)
	return out
}

var (
	configSections     = sections(reflect.TypeFor[Config](), "the top level")
	experimentSections = sections(reflect.TypeFor[Experiment](), "the experiment")
)

// explainYAML rewrites yaml's type errors in err with secs; other errors
// come back as they are.
func explainYAML(err error, secs map[string]section) error {
	var te *yaml.TypeError
	if !errors.As(err, &te) {
		return err
	}
	msgs := make([]string, len(te.Errors))
	for i, e := range te.Errors {
		msgs[i] = explainOne(e, secs)
	}
	if len(msgs) == 1 {
		return errors.New(msgs[0])
	}
	return errors.New("\n  " + strings.Join(msgs, "\n  ")) // one per line, under the file's name
}

func explainOne(e string, secs map[string]section) string {
	if m := unknownKey.FindStringSubmatch(e); m != nil {
		s, ok := secs[m[3]]
		if !ok {
			return e
		}
		msg := fmt.Sprintf("line %s: unknown key %q in %s", m[1], m[2], s.where)
		if guess := closest(m[2], s.keys); guess != "" {
			return msg + fmt.Sprintf("; did you mean %q?", guess)
		}
		return msg + fmt.Sprintf("; it takes %s", strings.Join(s.keys, ", "))
	}
	if m := duplicateKey.FindStringSubmatch(e); m != nil {
		if s, ok := secs[m[3]]; ok {
			return fmt.Sprintf("line %s: %q appears twice in %s; keep one", m[1], m[2], s.where)
		}
		return e
	}
	if m := wrongType.FindStringSubmatch(e); m != nil {
		return fmt.Sprintf("line %s: expected %s, found %s", m[1], wanted(m[4]), found(m[2], m[3]))
	}
	return e
}

// wanted says what a Go type looks like in YAML.
func wanted(goType string) string {
	switch {
	case strings.HasPrefix(goType, "[]"):
		return "a list (lines starting with -)"
	case strings.HasPrefix(goType, "map["), strings.HasPrefix(goType, "config."), strings.HasPrefix(goType, "faults."), strings.HasPrefix(goType, "*"):
		return "keys and values (key: value, one per line)"
	case strings.HasPrefix(goType, "int"), strings.HasPrefix(goType, "uint"):
		return "a whole number"
	case strings.HasPrefix(goType, "float"):
		return "a number"
	case goType == "bool":
		return "true or false"
	case goType == "string":
		return "text"
	}
	return goType
}

// found says what yaml found, from its tag and (truncated) value.
func found(tag, value string) string {
	switch tag {
	case "!!seq":
		return "a list"
	case "!!map":
		return "keys and values"
	case "!!null":
		return "nothing"
	}
	if value == "" {
		return "an empty value"
	}
	return fmt.Sprintf("%q", value)
}

// closest is the key name most likely meant by got: the same letters in
// another case, or one a typo or two away. "" if none is close.
func closest(got string, keys []string) string {
	for _, k := range keys {
		if strings.EqualFold(k, got) {
			return k
		}
	}
	best, bestDist := "", max(1, len(got)/3)+1
	for _, k := range keys {
		if d := editDistance(strings.ToLower(got), strings.ToLower(k)); d < bestDist {
			best, bestDist = k, d
		}
	}
	return best
}

// editDistance is how many letters must be added, removed, changed or swapped
// with the next one to turn a into b ("kidn" is 1 from "kind").
func editDistance(a, b string) int {
	d := make([][]int, len(a)+1)
	for i := range d {
		d[i] = make([]int, len(b)+1)
		d[i][0] = i
	}
	for j := range d[0] {
		d[0][j] = j
	}
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			d[i][j] = slices.Min([]int{d[i-1][j] + 1, d[i][j-1] + 1, d[i-1][j-1] + cost})
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return d[len(a)][len(b)]
}
