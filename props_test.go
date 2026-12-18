package neoforge_test

import (
	"testing"

	"github.com/berserker-brain/neoforge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type propsRole string

type propsBase struct {
	Created int64 `json:"created"`
}

type propsPerson struct {
	propsBase
	Labels   []string    `db:"labels"`
	ID       string      `json:"id"`
	Name     string      `json:"name"`
	Nick     string      `json:"nick,omitempty"`
	Age      *int64      `json:"age"`
	Score    *float64    `json:"score,omitempty"`
	Roles    []propsRole `json:"roles"`
	Tags     []string    `json:"tags,omitempty"`
	Active   bool        `json:"active,omitzero"`
	Secret   string      `json:"-"`
	NoTag    string
	internal string
}

func (propsPerson) GetLabel() string { return "PropsPerson" }

func TestProps(t *testing.T) {
	age := int64(40)
	p := propsPerson{
		propsBase: propsBase{Created: 7},
		Labels:    []string{"ignored"},
		ID:        "p1",
		Name:      "Ada",
		Age:       &age,
		Roles:     []propsRole{"owner"},
		Secret:    "s",
		NoTag:     "n",
		internal:  "i",
	}

	assert.Equal(t, map[string]any{
		"created": int64(7),
		"id":      "p1",
		"name":    "Ada",
		"age":     int64(40),
		"roles":   []propsRole{"owner"},
	}, neoforge.Props(p))

	// A pointer works the same, and a nil pointer without omitempty becomes nil.
	p.Age = nil
	props := neoforge.Props(&p)
	v, ok := props["age"]
	assert.True(t, ok)
	assert.Nil(t, v)

	// omitempty / omitzero fields appear once set.
	score := 1.5
	p.Nick, p.Score, p.Tags, p.Active = "ace", &score, []string{"x"}, true
	props = neoforge.Props(p)
	assert.Equal(t, "ace", props["nick"])
	assert.Equal(t, 1.5, props["score"])
	assert.Equal(t, []string{"x"}, props["tags"])
	assert.Equal(t, true, props["active"])
}

func TestProps_panicsOnNonStruct(t *testing.T) {
	assert.PanicsWithValue(t, "neoforge: Props: model must be a struct or a pointer to a struct, got string", func() { neoforge.Props("x") })
	assert.Panics(t, func() { neoforge.Props((*propsPerson)(nil)) })
}

func TestPropsPattern(t *testing.T) {
	p := propsPerson{ID: "p1", Name: "Ada"}

	pattern, params := neoforge.PropsPattern(p, "u", "id")
	assert.Equal(t, "{id: $u_id}", pattern)
	assert.Equal(t, map[string]any{"u_id": "p1"}, params)

	pattern, params = neoforge.PropsPattern(p, "u", "name", "id")
	assert.Equal(t, "{name: $u_name, id: $u_id}", pattern)
	assert.Len(t, params, 2)

	// No keys: every property in struct field order.
	pattern, params = neoforge.PropsPattern(p, "u")
	assert.Equal(t, "{created: $u_created, id: $u_id, name: $u_name, age: $u_age, roles: $u_roles}", pattern)
	assert.Len(t, params, 5)

	assert.PanicsWithValue(t,
		`neoforge: PropsPattern(neoforge_test.propsPerson): "email" is not a property of the model; properties are the json tag names (fields tagged omitempty are left out when empty)`,
		func() { neoforge.PropsPattern(p, "u", "email") })
}

func TestPropsPattern_quotesOddNames(t *testing.T) {
	type odd struct {
		V string `json:"odd-name"`
	}
	pattern, params := neoforge.PropsPattern(odd{V: "x"}, "n")
	assert.Equal(t, "{`odd-name`: $`n_odd-name`}", pattern)
	assert.Equal(t, map[string]any{"n_odd-name": "x"}, params)
}

func TestMergeParams(t *testing.T) {
	assert.Equal(t,
		map[string]any{"a": 1, "b": 3},
		neoforge.MergeParams(map[string]any{"a": 1, "b": 2}, map[string]any{"b": 3}, nil))
}

// TestProps_roundTrip writes with Props / PropsPattern and reads back through
// the same json tags. It only touches its own PropsPerson nodes.
func TestProps_roundTrip(t *testing.T) {
	cleanup := func() { db.RunQuery(&neoforge.CypherQuery{Query: "MATCH (n:PropsPerson) DETACH DELETE n"}) }
	cleanup()
	t.Cleanup(cleanup)

	label := propsPerson{}.GetLabel()
	age := int64(40)
	p := propsPerson{propsBase: propsBase{Created: 7}, ID: "p1", Name: "Ada", Age: &age, Roles: []propsRole{"owner"}}

	create := neoforge.CypherQuery{
		Query:  "CREATE (u:" + label + " $props)",
		Params: map[string]any{"props": neoforge.Props(p)},
	}
	db.RunQuery(&create)
	require.NoError(t, create.Error)

	// MERGE on identity, then update: Nick is set, Age is removed (nil pointer).
	p.Nick, p.Age = "ace", nil
	pattern, params := neoforge.PropsPattern(p, "u", "id")
	merge := neoforge.CypherQuery{
		Query:  "MERGE (u:" + label + " " + pattern + ") SET u += $props",
		Params: neoforge.MergeParams(params, map[string]any{"props": neoforge.Props(p)}),
	}
	db.RunQuery(&merge)
	require.NoError(t, merge.Error)
	assert.Equal(t, 0, merge.Stats.NodesCreated)

	var rows []struct {
		U propsPerson `key:"u"`
	}
	read := neoforge.CypherQuery{Query: "MATCH (u:" + label + ") RETURN u", Result: &rows}
	db.RunReadQuery(&read)
	require.NoError(t, read.Error)
	require.Len(t, rows, 1)

	got := rows[0].U
	assert.Equal(t, []string{label}, got.Labels)
	assert.Equal(t, int64(7), got.Created)
	assert.Equal(t, "p1", got.ID)
	assert.Equal(t, "Ada", got.Name)
	assert.Equal(t, "ace", got.Nick)
	assert.Nil(t, got.Age)
	assert.Equal(t, []propsRole{"owner"}, got.Roles)
}
