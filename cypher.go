package neoforge

import (
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sort"
	"strings"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
)

// ErrNoRecords is returned by ParseResult when a query yields no records and
// CypherQuery.EmptyOk is false. Compare against it with errors.Is.
var ErrNoRecords = errors.New("neoforge: no records found; set CypherQuery.EmptyOk to true if an empty result is valid")

type CypherQuery struct {
	Query  string
	Params map[string]any
	//must be a pointer to a slice of structs with key tags
	//
	//if it is left nil, it will not attempt to parse the result
	Result any
	Error  error
	//if true, it will return result as an empty slice with no error
	EmptyOk bool
	Stats   *Stats
	// Debug logs the query, columns, result, and any mapping error through
	// slog at Info level.
	Debug bool
}

type CypherTransaction struct {
	Queries    []*CypherQuery
	OnCommit   func()
	OnRollback func()
}

// ParseResult maps result records into cypher.Result. Mapping stops at the
// first record that fails; records mapped before it stay in Result.
func (cypher *CypherQuery) ParseResult(result *neo4j.EagerResult) {
	if cypher.Result == nil {
		return
	}

	if len(result.Records) == 0 {
		if !cypher.EmptyOk {
			cypher.Error = ErrNoRecords
		}
		cypher.debugLog(result, reflect.Value{}, -1)
		return
	}

	cypher.validateResultStruct()
	if cypher.Error != nil {
		return
	}

	slice := reflect.ValueOf(cypher.Result).Elem()
	elemType := slice.Type().Elem()

	failedRecord := -1
	for i, record := range result.Records {
		elem := reflect.New(elemType).Elem()
		if err := decodeRecord(elem, record); err != nil {
			cypher.Error = fmt.Errorf("neoforge: mapping record %d into %s: %w", i, typeName(elemType), err)
			failedRecord = i
			break
		}
		slice.Set(reflect.Append(slice, elem))
	}

	cypher.debugLog(result, slice, failedRecord)
}

func (cypher *CypherQuery) validateResultStruct() {
	resVal := reflect.ValueOf(cypher.Result)
	if resVal.Kind() != reflect.Ptr || resVal.IsNil() || resVal.Elem().Kind() != reflect.Slice {
		cypher.Error = fmt.Errorf("neoforge: CypherQuery.Result must be a pointer to a slice of structs (*[]T), got %T. Set CypherQuery.Result to nil if you don't want results", cypher.Result)
		return
	}

	elemType := resVal.Elem().Type().Elem()
	if elemType.Kind() == reflect.Ptr {
		suggestion := "use *[]T instead of *[]*T"
		if elemType.Elem().Name() != "" {
			suggestion = fmt.Sprintf("use *[]%s instead of *[]%s", elemType.Elem(), elemType)
		}
		cypher.Error = fmt.Errorf("neoforge: CypherQuery.Result slice elements must be structs, not pointers; %s", suggestion)
		return
	}

	if elemType.Kind() != reflect.Struct {
		cypher.Error = fmt.Errorf("neoforge: CypherQuery.Result slice elements must be structs with key tags, got %s", elemType)
	}
}

// keyTag reads a field's `key` tag and reports whether it allows a missing value.
// fromMap selects the wording of the error for structs decoded from a Cypher map.
func keyTag(sf reflect.StructField, parent reflect.Type, fromMap bool) (string, bool, error) {
	tag := sf.Tag.Get("key")
	if tag == "" {
		if fromMap {
			suggestion := `key:"<map key>"`
			if name, ok := jsonName(sf); ok {
				suggestion = fmt.Sprintf("key:%q", name)
			}
			return "", false, fmt.Errorf("field %s in %s has no key tag; add %s. Structs decoded from a Cypher map use key tags; json tags are only used for nodes and relationships", sf.Name, typeName(parent), suggestion)
		}
		return "", false, fmt.Errorf("field %s has no key tag; add key:\"<column name>\" matching a RETURN column", sf.Name)
	}
	name, opts, _ := strings.Cut(tag, ",")
	return name, strings.Contains(opts, "omitempty"), nil
}

// typeName names a type for error messages without dumping the full
// definition of anonymous structs.
func typeName(t reflect.Type) string {
	if t.Name() == "" && t.Kind() == reflect.Struct {
		return "anonymous struct"
	}
	return t.String()
}

func jsonName(sf reflect.StructField) (string, bool) {
	name, _, _ := strings.Cut(sf.Tag.Get("json"), ",")
	return name, name != "" && name != "-"
}

func decodeRecord(elem reflect.Value, record *neo4j.Record) error {
	t := elem.Type()
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		key, nullable, err := keyTag(sf, t, false)
		if err != nil {
			return err
		}

		value, ok := record.Get(key)
		if !ok {
			if nullable {
				continue
			}
			return missingColumnError(sf.Name, key, record.Keys)
		}

		if err := decodeValue(value, elem.Field(i)); err != nil {
			return fmt.Errorf("field %s (key %q): %w", sf.Name, key, err)
		}
	}
	return nil
}

func missingColumnError(fieldName, key string, columns []string) error {
	hint := fmt.Sprintf("alias the expression in Cypher (RETURN <expr> AS %s)", key)
	for _, c := range columns {
		if strings.HasSuffix(c, "."+key) {
			hint = fmt.Sprintf("alias the column in Cypher (RETURN %s AS %s)", c, key)
			break
		}
	}
	return fmt.Errorf("field %s (key %q): the query returned no column %q; returned columns are [%s]. Either %s, or tag the field key:\"%s,omitempty\" if the column can be missing",
		fieldName, key, key, strings.Join(columns, ", "), hint, key)
}

// decodeValue stores a Neo4j value into field. A nil value leaves the field at
// its zero value.
func decodeValue(value any, field reflect.Value) error {
	if value == nil {
		return nil
	}

	ft := field.Type()
	if ft.Kind() == reflect.Ptr {
		nv := reflect.New(ft.Elem())
		if err := decodeValue(value, nv.Elem()); err != nil {
			return err
		}
		field.Set(nv)
		return nil
	}

	if reflect.TypeOf(value).AssignableTo(ft) {
		field.Set(reflect.ValueOf(value))
		return nil
	}

	switch ft.Kind() {
	case reflect.Struct:
		return decodeStruct(value, field)
	case reflect.Slice:
		return decodeSlice(value, field)
	}
	return mismatchError(value, ft)
}

func decodeStruct(value any, field reflect.Value) error {
	switch v := value.(type) {
	case neo4j.Node:
		handleCustomNodeTags(field, v)
		if err := jsonDecoder(v.Props, field); err != nil {
			return fmt.Errorf("decoding node properties into %s (properties are matched by json tags): %w", typeName(field.Type()), err)
		}
		return nil
	case neo4j.Relationship:
		handleCustomRelationshipTags(field, v)
		if err := jsonDecoder(v.Props, field); err != nil {
			return fmt.Errorf("decoding relationship properties into %s (properties are matched by json tags): %w", typeName(field.Type()), err)
		}
		return nil
	case map[string]any:
		return decodeMap(v, field)
	}
	return fmt.Errorf("cannot decode a Neo4j %T into struct %s. Struct fields accept a node, a relationship, or a map: return the whole node (RETURN u) or a map (RETURN {name: u.name} AS u), or change the field to %T",
		value, typeName(field.Type()), value)
}

func decodeSlice(value any, field reflect.Value) error {
	rv := reflect.ValueOf(value)
	if rv.Kind() != reflect.Slice {
		return mismatchError(value, field.Type())
	}

	out := reflect.MakeSlice(field.Type(), rv.Len(), rv.Len())
	for i := 0; i < rv.Len(); i++ {
		if err := decodeValue(rv.Index(i).Interface(), out.Index(i)); err != nil {
			return fmt.Errorf("list element %d: %w", i, err)
		}
	}
	field.Set(out)
	return nil
}

func decodeMap(m map[string]any, field reflect.Value) error {
	t := field.Type()
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		key, nullable, err := keyTag(sf, t, true)
		if err != nil {
			return err
		}

		v, ok := m[key]
		if !ok {
			if nullable {
				continue
			}
			keys := make([]string, 0, len(m))
			for k := range m {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			return fmt.Errorf("field %s (key %q): the map has no key %q; its keys are [%s]. Add it to the map in Cypher, or tag the field key:\"%s,omitempty\" if it can be missing",
				sf.Name, key, key, strings.Join(keys, ", "), key)
		}

		if err := decodeValue(v, field.Field(i)); err != nil {
			return fmt.Errorf("field %s (key %q): %w", sf.Name, key, err)
		}
	}
	return nil
}

// mismatchError explains why a Neo4j value cannot be stored in a Go type and
// how to fix it.
func mismatchError(value any, target reflect.Type) error {
	base := fmt.Sprintf("cannot store a Neo4j value of type %T in a field of type %s", value, typeName(target))

	var hint string
	switch value.(type) {
	case int64:
		switch target.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			hint = "Neo4j integers are always int64; change the field to int64 (or *int64 if it can be null)"
		}
	case float64:
		if target.Kind() == reflect.Float32 {
			hint = "Neo4j floats are always float64; change the field to float64"
		}
	case []any:
		if target.Kind() != reflect.Slice {
			hint = "the value is a list; use a slice field such as []string or []any"
		}
	case map[string]any:
		if target.Kind() == reflect.Map {
			hint = "Neo4j maps decode as map[string]any; use map[string]any or a struct with key tags"
		} else {
			hint = "the value is a map; use a struct with key tags or map[string]any"
		}
	case neo4j.Node:
		hint = "the value is a whole node; return a property instead (RETURN u.name AS name), or use a neo4j.Node or struct field"
	case neo4j.Relationship:
		hint = "the value is a whole relationship; return a property instead (RETURN r.since AS since), or use a neo4j.Relationship or struct field"
	}
	if hint == "" {
		hint = fmt.Sprintf("change the field to %T, or convert the value in Cypher (toInteger, toFloat, toString)", value)
	}
	return fmt.Errorf("%s; %s", base, hint)
}

// debugLog reports the mapping outcome through slog when Debug is set.
// failedRecord is the index of the record that failed to map, or -1.
func (cypher *CypherQuery) debugLog(result *neo4j.EagerResult, slice reflect.Value, failedRecord int) {
	if !cypher.Debug {
		return
	}

	attrs := []any{
		"query", cypher.Query,
		"columns", result.Keys,
		"records", len(result.Records),
	}

	if t := reflect.TypeOf(cypher.Result); t != nil && t.Kind() == reflect.Ptr && t.Elem().Kind() == reflect.Slice && t.Elem().Elem().Kind() == reflect.Struct {
		elemType := t.Elem().Elem()
		keys := make([]string, 0, elemType.NumField())
		for i := 0; i < elemType.NumField(); i++ {
			keys = append(keys, elemType.Field(i).Tag.Get("key"))
		}
		attrs = append(attrs, "result_keys", keys)
	}
	if slice.IsValid() {
		attrs = append(attrs, "result", slice.Interface())
	}
	if failedRecord >= 0 {
		attrs = append(attrs, "failed_record", result.Records[failedRecord].AsMap())
	}
	if cypher.Error != nil {
		attrs = append(attrs, "err", cypher.Error)
	}

	slog.Info("neoforge: debug", attrs...)
}
