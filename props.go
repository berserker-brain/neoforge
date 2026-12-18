package neoforge

import (
	"fmt"
	"reflect"
	"regexp"
	"strings"
)

// Props returns a model's persisted properties as a map, ready to pass as a
// single Cypher parameter:
//
//	CREATE (u:User $props)
//	MATCH (u:User {id: $id}) SET u += $props
//	CREATE (a)-[r:MEMBER_OF $props]->(b)
//
// It reads the same json tags that ParseNode and ParseRelationship decode with,
// so what you write is what you read back:
//
//   - The key is the json tag name. Fields with no json tag, a "-" json tag, or a
//     db tag (labels / relationship type), and unexported fields, are skipped.
//   - ",omitempty" skips the field when it is empty by encoding/json's rules
//     (false, 0, "", nil pointer, empty slice or map). ",omitzero" skips it when
//     it is the zero value. Use one of these for optional properties, so a
//     partial update (SET u += $props) doesn't overwrite them with zero values.
//   - A nil pointer without omitempty becomes nil. Neo4j treats a null property
//     as absent, so SET u += $props removes that property.
//   - A non-nil pointer is dereferenced. Other values are passed as-is; the
//     driver rejects types Neo4j can't store (structs other than time and
//     spatial types, maps), and q.Error says so.
//   - Embedded structs without a json tag are flattened, as encoding/json does.
//
// model must be a struct or a pointer to one; anything else panics, because it
// is a programming error that the first test run will hit.
func Props(model any) map[string]any {
	fields := modelFields("Props", model)
	props := make(map[string]any, len(fields))
	for _, f := range fields {
		props[f.name] = f.value
	}
	return props
}

// PropsPattern renders a model's properties as a Cypher map literal plus the
// parameters it binds. Use it where Cypher doesn't accept a map parameter,
// mainly MERGE:
//
//	pattern, params := neoforge.PropsPattern(u, "u", "id")
//	// pattern == "{id: $u_id}", params == map[string]any{"u_id": u.ID}
//	q := neoforge.CypherQuery{
//	    Query:  "MERGE (u:" + u.GetLabel() + " " + pattern + ") SET u += $props",
//	    Params: neoforge.MergeParams(params, map[string]any{"props": neoforge.Props(u)}),
//	}
//
// Each parameter is named <prefix>_<property>, so patterns for several models
// with different prefixes can share one query. Field rules are the same as
// Props. With no keys, every property is included, in struct field order. With
// keys, only those properties are included, in the order given; MERGE should
// match on the model's identity (its key or unique properties), not on every
// property. A key that isn't one of the model's properties panics, for the same
// reason as a non-struct model.
func PropsPattern(model any, prefix string, keys ...string) (string, map[string]any) {
	fields := modelFields("PropsPattern", model)
	if len(keys) > 0 {
		byName := make(map[string]propField, len(fields))
		for _, f := range fields {
			byName[f.name] = f
		}
		selected := make([]propField, 0, len(keys))
		for _, k := range keys {
			f, ok := byName[k]
			if !ok {
				panic(fmt.Sprintf("neoforge: PropsPattern(%T): %q is not a property of the model; properties are the json tag names (fields tagged omitempty are left out when empty)", model, k))
			}
			selected = append(selected, f)
		}
		fields = selected
	}

	parts := make([]string, len(fields))
	params := make(map[string]any, len(fields))
	for i, f := range fields {
		param := prefix + "_" + f.name
		parts[i] = quoteIdent(f.name) + ": $" + quoteIdent(param)
		params[param] = f.value
	}
	return "{" + strings.Join(parts, ", ") + "}", params
}

// MergeParams combines parameter maps into a new map. A later map wins when
// two share a key.
func MergeParams(maps ...map[string]any) map[string]any {
	out := make(map[string]any)
	for _, m := range maps {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

type propField struct {
	name  string
	value any
}

func modelFields(fn string, model any) []propField {
	v := reflect.ValueOf(model)
	for v.Kind() == reflect.Ptr {
		if v.IsNil() {
			panic(fmt.Sprintf("neoforge: %s: model is a nil %T", fn, model))
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		panic(fmt.Sprintf("neoforge: %s: model must be a struct or a pointer to a struct, got %T", fn, model))
	}
	var out []propField
	collectFields(v, &out)
	return out
}

func collectFields(v reflect.Value, out *[]propField) {
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		fv := v.Field(i)
		tag, hasTag := sf.Tag.Lookup("json")

		if sf.Anonymous && !hasTag {
			ft := sf.Type
			if ft.Kind() == reflect.Ptr {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				if fv.Kind() == reflect.Ptr {
					if fv.IsNil() {
						continue
					}
					fv = fv.Elem()
				}
				collectFields(fv, out)
				continue
			}
		}

		if !sf.IsExported() || !hasTag || sf.Tag.Get("db") != "" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		if name == "-" || name == "" {
			continue
		}
		if hasOpt(opts, "omitempty") && isEmptyValue(fv) {
			continue
		}
		if hasOpt(opts, "omitzero") && fv.IsZero() {
			continue
		}

		var value any
		if fv.Kind() == reflect.Ptr {
			if !fv.IsNil() {
				value = fv.Elem().Interface()
			}
		} else {
			value = fv.Interface()
		}
		*out = append(*out, propField{name: name, value: value})
	}
}

func hasOpt(opts, want string) bool {
	for _, o := range strings.Split(opts, ",") {
		if o == want {
			return true
		}
	}
	return false
}

// isEmptyValue mirrors encoding/json's omitempty rule.
func isEmptyValue(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Array, reflect.Map, reflect.Slice, reflect.String:
		return v.Len() == 0
	case reflect.Bool:
		return !v.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int() == 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return v.Uint() == 0
	case reflect.Float32, reflect.Float64:
		return v.Float() == 0
	case reflect.Interface, reflect.Ptr:
		return v.IsNil()
	}
	return false
}

var plainIdent = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// quoteIdent backtick-quotes a property or parameter name that isn't a plain
// Cypher identifier (e.g. one containing a dash).
func quoteIdent(s string) string {
	if plainIdent.MatchString(s) {
		return s
	}
	return "`" + strings.ReplaceAll(s, "`", "``") + "`"
}
