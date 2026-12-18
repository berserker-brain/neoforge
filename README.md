# neoforge

A small Go package on top of [neo4j-go-driver/v5](https://github.com/neo4j/neo4j-go-driver) for HubHive services. It:

- runs Cypher against Neo4j and maps result rows into structs using `key` tags,
- runs several queries in one read or write transaction, with optional commit/rollback callbacks,
- decodes `neo4j.Node` / `neo4j.Relationship` values into structs using `json` tags,
- turns model structs into write parameters using the same `json` tags ([`Props` and `PropsPattern`](#writing-models-props-and-propspattern)),
- declares constraints and indexes on your model structs and applies them at startup (the [`schema`](#schema-management-schema-subpackage) subpackage).

> [!IMPORTANT]
> **Read [RECOMMENDED_USAGE.md](RECOMMENDED_USAGE.md) before using neoforge in a service.** This README is the reference for each feature. The guide explains how they fit together: one repository per database user, models in their own package, labels and relationship types taken from the models, writes built with `Props`, `RunReadQuery` for reads, `ErrNoRecords` as 404, and schema declared with struct tags. Code that skips it tends to end up with label strings, relationship registries and property lists duplicated across the codebase.

## Install

```bash
go get github.com/berserker-brain/neoforge
```

Requires Go 1.23+.

```go
import (
    "github.com/berserker-brain/neoforge"
    "github.com/berserker-brain/neoforge/schema" // only if you use schema management
)
```

## Connecting

### From environment variables: `NewCypherRepository`

```go
repo := neoforge.NewCypherRepository()
defer repo.Driver.Close(repo.Ctx)
```

`NewCypherRepository()` reads the following from the process environment. It does **not** load a `.env` file; do that yourself (e.g. with [godotenv](https://github.com/joho/godotenv)) if you need to. It **panics** if any of them are empty, and the panic message names the missing variables.

| Variable | Purpose |
|----------|---------|
| `NEO4J_URI` | Bolt URI, e.g. `neo4j://localhost:7687` |
| `NEO4J_USERNAME` | Neo4j user |
| `NEO4J_PASSWORD` | Neo4j password |
| `NEO4J_DATABASE` | Database name |

### Manual setup: `NewDriver`

```go
driver, ctx := neoforge.NewDriver(uri, user, pass)
defer driver.Close(ctx)

repo := &neoforge.CypherRepository{
    Driver:   driver,
    Ctx:      ctx,
    Database: "neo4j",
}
```

`NewDriver` creates the driver with these pool settings: 50 connections, 60-minute connection lifetime, 5-second acquisition and socket-connect timeouts, and TCP keepalive (see [`config.go`](config.go)).

**Startup is deliberately lenient.** `NewDriver` panics only if the driver itself cannot be created (for example, a malformed URI). If Neo4j is *unreachable*, it logs the error with `slog.Error` (credentials are removed from the URI) and still returns the driver. That way a service boots even while the database is down. Queries return errors until the database is reachable, and the driver reconnects on its own after that. Don't treat a successful `NewDriver` call as proof that the database is up.

`ctx` is a `context.Background()` that the repository uses for every query, so there is no per-call cancellation or timeout.

## Running queries

### `RunQuery` and `RunReadQuery`

Both run one statement (auto-commit, eager results). They never return an error directly. Check `q.Error` afterwards.

- **`RunQuery`** runs in write mode. Use it for queries that write.
- **`RunReadQuery`** runs in read mode. Use it for queries that only read. The server rejects any write in the query (`q.Error` starts with `neoforge: write in read mode`), so a read path can't change data by mistake. In a cluster, read mode also routes the query to followers or read replicas instead of the leader. Reads still see your app's earlier writes, because the driver's bookmarks keep them causally consistent.

```go
var rows []struct {
    Name  string `key:"name"`
    Count int64  `key:"count"`
}

q := neoforge.CypherQuery{
    Query:   "MATCH (u:User {org: $org}) RETURN u.name AS name, count(*) AS count",
    Params:  map[string]any{"org": "hubhive"},
    Result:  &rows,
    EmptyOk: true,
}
repo.RunReadQuery(&q)
if q.Error != nil {
    return q.Error
}
// rows is filled; q.Stats has counters and timings
```

### `RunQuickQuery`

A generic shorthand for the common case. It always sets `EmptyOk: true` and runs through `RunQuery` (write mode).

```go
type row struct {
    Name string `key:"name"`
}

rows, err := neoforge.RunQuickQuery[row](repo, "MATCH (u:User) RETURN u.name AS name", nil)
```

### `CypherQuery` fields

| Field | Set by | Meaning |
|-------|--------|---------|
| `Query` | you | Cypher string |
| `Params` | you | `map[string]any` for `$parameters` |
| `Result` | you | Optional. A `*[]YourStruct` to fill, or `nil` to skip result mapping |
| `EmptyOk` | you | If `false` (default) and `Result` is set, zero rows sets `Error` to `ErrNoRecords` |
| `Debug` | you | Logs the query, the returned columns, your `key` tags, the mapped result, and (on failure) the record that failed. Uses `slog` at Info level. Useful when a field won't map |
| `Error` | library | Set on any failure: Neo4j error, mapping error, or `ErrNoRecords` |
| `Stats` | library | Filled after a successful run (see [Stats](#stats)) |

### Empty results

When `Result` is set and the query returns no rows:

- `EmptyOk: true`: no error, and the slice is left empty.
- `EmptyOk: false` (default): `q.Error` is `neoforge.ErrNoRecords`.

```go
if errors.Is(q.Error, neoforge.ErrNoRecords) {
    // not found
}
```

`EmptyOk` has no effect when `Result` is `nil`.

## Mapping results into structs

`Result` must be a **pointer to a slice of structs**, `*[]T`. Each record becomes one `T`. Anything else, including `[]T` (no pointer) and `*[]*T`, sets `q.Error` and leaves the slice untouched.

Mapping stops at the first record that fails. `q.Error` names that record, and records mapped before it stay in `Result`.

Every field in `T` needs a `key:"<column>"` tag that matches a `RETURN` column name or alias. A field without a `key` tag is an error.

```go
var rows []struct {
    User    neo4j.Node         `key:"u"`         // raw driver node
    Rel     neo4j.Relationship `key:"r"`         // raw driver relationship
    Friend  UserNode           `key:"f"`         // node decoded into your struct (see below)
    Tags    []string           `key:"tags"`      // list
    Address *Address           `key:"addr"`      // map -> struct, via nested key tags
    Nick    string             `key:"nick,omitempty"`
}
```

Supported field types:

- **Primitives** (`string`, `int64`, `float64`, `bool`, …). The Neo4j value must be directly assignable to the field type, with no conversion. Neo4j integers are `int64`, so an `int` field fails. Use `int64`.
- **`neo4j.Node` / `neo4j.Relationship`**, assigned as-is.
- **Your own structs, decoded from a node or relationship.** Properties are decoded through `encoding/json` using `json` tags, and `db` tags fill in labels or the relationship type. This works the same way as [`ParseNode`/`ParseRelationship`](#parsenode-and-parserelationship).
- **Your own structs, decoded from a Cypher map** (e.g. `RETURN {city: a.city, zip: a.zip} AS addr`). The nested struct uses `key` tags, not `json` tags, and decoding recurses.
- **Slices** of any of the above (e.g. `collect(n) AS nodes` into `[]UserNode`).
- **Pointers** to any of the above. The pointer stays `nil` when the value is null.

### Missing and null columns

- A column that is **missing** from the result is an error unless the tag has `,omitempty` (`key:"nick,omitempty"`). With `,omitempty` the field keeps its zero value.
- A column that is present but **null** is always skipped, and the field keeps its zero value.

### Decoding nodes into your own types

```go
type UserNode struct {
    Labels    []string `db:"labels"`      // filled from the node's labels
    FirstName string   `json:"first_name"`
    Email     string   `json:"email"`
    Phone     int64    `json:"phone"`
}

var rows []struct {
    U UserNode `key:"u"` // matches "RETURN u"
}

q := neoforge.CypherQuery{Query: "MATCH (u:User) RETURN u LIMIT 10", Result: &rows, EmptyOk: true}
repo.RunQuery(&q)
```

See [`cypher_test.go`](cypher_test.go) for worked examples of every shape, including `TestParseResult_theBehemoth`.

## Transactions

`RunReadTransaction` and `RunWriteTransaction` run every query in a `CypherTransaction`, in order, inside one managed transaction.

```go
var created []struct {
    ID string `key:"id"`
}

tx := neoforge.CypherTransaction{
    Queries: []*neoforge.CypherQuery{
        {Query: "CREATE (u:User {id: $id}) RETURN u.id AS id", Params: map[string]any{"id": "123"}, Result: &created},
        {Query: "MATCH (o:Org {id: $org}), (u:User {id: $id}) CREATE (u)-[:MEMBER_OF]->(o)", Params: map[string]any{"id": "123", "org": "hh"}},
    },
    OnCommit:   func() { log.Println("committed") },
    OnRollback: func() { log.Println("rolled back") },
}

if err := repo.RunWriteTransaction(&tx); err != nil {
    // tx.Queries[i].Error tells you which query failed
}
```

How it behaves:

- **Any failure rolls back the whole transaction** and returns the error. That includes a Neo4j error, a mapping error, or `ErrNoRecords` on a query with `Result` set and `EmptyOk: false`. The returned error ends with `(transaction query 2 of 3)` and wraps that query's `Error`, so `errors.Is` / `errors.As` still work. `OnRollback` runs if it is set.
- On success, `OnCommit` runs if it is set.
- Each query's `Result` and `Stats` are filled just as they are with `RunQuery`.
- Writes inside `RunReadTransaction` fail with a Neo4j error and roll back.
- The driver may retry a managed transaction on transient errors (e.g. a cluster leader change). Your queries can therefore run more than once, but the callbacks run only once.

## `ParseNode` and `ParseRelationship`

If you already have a `neo4j.Node` or `neo4j.Relationship` (from a lower-level driver call, or a `neo4j.Node` field in a result row), you can decode it into a struct:

```go
u, err := neoforge.ParseNode[UserNode](node)

type MemberOf struct {
    Type  string `db:"label"`   // filled from the relationship type
    Since int64  `json:"since"`
}
m, err := neoforge.ParseRelationship[MemberOf](rel)
```

- Properties are decoded via `encoding/json`, so use `json:"..."` tags.
- On nodes, a `db` tag containing `labels` fills the field (which must be `[]string`) with the node's labels.
- On relationships, a `db` tag containing `label` fills the field (which must be `string`) with the relationship type.
- `T` must be a struct.

## Writing models: `Props` and `PropsPattern`

These go the other way from `ParseNode`: they turn a struct into Cypher parameters, using the same `json` tags. Whatever you write with them reads back through `ParseNode` or a model field in a result row.

```go
u := models.User{ID: "u1", Email: "ada@example.com", Name: "Ada"}

// CREATE and SET +=: one map parameter.
create := neoforge.CypherQuery{
    Query:  "CREATE (u:" + u.GetLabel() + " $props)",
    Params: map[string]any{"props": neoforge.Props(u)},
}

// MERGE can't take a map parameter, so render a map literal for the identity.
match, params := neoforge.PropsPattern(u, "u", "id") // "{id: $u_id}", {"u_id": "u1"}
upsert := neoforge.CypherQuery{
    Query:  "MERGE (u:" + u.GetLabel() + " " + match + ") SET u += $props",
    Params: neoforge.MergeParams(params, map[string]any{"props": neoforge.Props(u)}),
}
```

| Function | Returns |
|----------|---------|
| `Props(model)` | `map[string]any` of the model's properties |
| `PropsPattern(model, prefix, keys...)` | A map literal such as `{id: $u_id}` and the parameters it uses. Parameters are named `<prefix>_<property>`. With no `keys`, every property is included, in field order. With `keys`, only those properties, in that order |
| `MergeParams(maps...)` | One map combining all of them. Later maps win on duplicate keys |

Which fields become properties:

- The key is the `json` tag name. A field is skipped when it has no `json` tag, has `json:"-"`, has a `db` tag (labels / relationship type), or is unexported.
- `,omitempty` skips the field when it's empty by `encoding/json`'s rules (`false`, `0`, `""`, nil pointer, empty slice or map). `,omitzero` skips it when it's the zero value.
- A nil pointer without `omitempty` becomes `nil`. Neo4j treats a null property as absent, so `SET n += $props` **removes** that property.
- A non-nil pointer is dereferenced. Every other value is passed through unchanged, including named types such as `type Role string`. If Neo4j can't store a value (a nested struct, a map), the driver rejects it and the error ends up in `q.Error`.
- Fields of embedded structs that have no `json` tag are flattened into the parent, as `encoding/json` does.

`SET n += $props` writes every field that isn't skipped. A zero-valued field without `omitempty` therefore overwrites the stored value; see [Partial updates](RECOMMENDED_USAGE.md#partial-updates).

Both functions **panic** if `model` isn't a struct or a non-nil pointer to one. `PropsPattern` also panics when a key isn't one of the model's properties. Both are programming errors, and the first test that runs the code will hit them.

## Stats

After a successful query, `q.Stats` holds the statement type, timings (`ResultAvailableAfter`, `ResultConsumedAfter`), update counters (`NodesCreated`, `PropertiesSet`, `ConstraintsAdded`, …), and the server's `Notifications`. Call `q.Stats.Print()` to print the non-zero counters and all notifications to stdout.

Neo4j **WARNING** notifications (other than `UnknownLabelWarning`) are logged automatically after every query with `slog.Warn`. The log includes `code`, `category`, `title`, `description`, and the position in the query when Neo4j reports one.

## Errors

Every error starts with `neoforge:` (or `neoforge/schema:` in the schema package) and tries to say how to fix the problem.

**Neo4j errors** end up on `CypherQuery.Error` and are also returned from the transaction functions. They are wrapped with `%w`, so you can still inspect the driver's error:

```go
var neoErr *neo4j.Neo4jError
if errors.As(q.Error, &neoErr) {
    log.Println(neoErr.Code)
}
```

Four common client errors get a short category, and they are also logged with `slog.Warn` (attributes `category`, `code`, `err`):

| Neo4j code | Error prefix |
|------------|--------------|
| `Neo.ClientError.Statement.SyntaxError` | `neoforge: syntax error: ` |
| `Neo.ClientError.Schema.ConstraintValidationFailed` | `neoforge: constraints failed: ` |
| `Neo.ClientError.Statement.ParameterMissing` | `neoforge: missing parameters (pass them in CypherQuery.Params): ` |
| `Neo.ClientError.Statement.AccessMode` | `neoforge: write in read mode (use RunQuery or RunWriteTransaction for queries that write): ` |

**Mapping errors** say which record, field, and key failed, and how to fix it. For example:

```
neoforge: mapping record 0 into main.Row: field Name (key "name"): the query returned no column "name";
returned columns are [u.name]. Either alias the column in Cypher (RETURN u.name AS name), or tag the
field key:"name,omitempty" if the column can be missing
```

```
neoforge: mapping record 0 into main.Row: field Age (key "age"): cannot store a Neo4j value of type int64
in a field of type int; Neo4j integers are always int64; change the field to int64 (or *int64 if it can be null)
```

Set `Debug: true` on the query to also log the returned columns and the record that failed.

### Logging

neoforge logs through the default `log/slog` logger, so its output follows whatever handler your service installs (`slog.SetDefault`). It logs in these cases:

| Level | When |
|-------|------|
| `Error` | `NewDriver` can't reach Neo4j at startup |
| `Warn` | One of the four Neo4j client errors above; a Neo4j WARNING notification |
| `Info` | `Debug: true` query output |
| `Error`/`Warn`/`Info` | `schema.Apply` progress and problems (see below) |

`Stats.Print()` is the exception: it prints to stdout because you call it explicitly.

## Schema management (`schema` subpackage)

`schema` lets each model struct declare its own Neo4j constraints and indexes. `schema.Apply` then creates them at startup. Apply is **additive and idempotent**: every statement is `CREATE … IF NOT EXISTS`, so it's safe to run on every boot. It never drops anything.

### 1. Declare schema on your models

A model must implement **`GetLabel() string`** (node) or **`GetRelType() string`** (relationship). If it implements both, it is treated as a node. Then add `neo` tags. The property name comes from the field's `json` tag, so a field with a `neo` tag must also have a `json` tag that isn't `-`.

```go
type User struct {
    ID     string   `json:"id"     neo:"unique"`
    Email  string   `json:"email"  neo:"unique,type"`
    Handle string   `json:"handle" neo:"index"`
    Bio    string   `json:"bio"    neo:"index:text"`
    Roles  []string `json:"roles"  neo:"exists,type"`
}

func (User) GetLabel() string { return "User" }
```

Tag directives (comma-separated, can be combined):

| Directive | Creates | Enterprise only? |
|-----------|---------|------------------|
| `unique` | Uniqueness constraint | Nodes: no. Relationships: **yes** |
| `key` | Node key / relationship key constraint | **yes** |
| `exists` | Existence (`IS NOT NULL`) constraint | **yes** |
| `type` | Property-type constraint (`IS :: STRING`), type derived from the Go field type | **yes** |
| `index` or `index:range` | Range index | no |
| `index:text` | Text index | no |
| `index:point` | Point index | no |

For `type`, Go types map as follows: `string` → `STRING`, `bool` → `BOOLEAN`, integer kinds → `INTEGER`, float kinds → `FLOAT`, slices → `LIST<… NOT NULL>`, and pointers are followed. Other types (structs, maps, `time.Time`) produce an error.

Redundant objects on the same field are removed automatically:

- A `unique` or `key` constraint already creates a backing range index, so an extra `index` is dropped. `index:text` and `index:point` are kept.
- `key` already enforces uniqueness and existence, so `unique` and `exists` alongside it are dropped.

Only the struct's own top-level fields are scanned. Fields of embedded structs are not.

### 2. Composite, full-text, and vector indexes

A single-field tag can't express these. Implement `SchemaObjects() []schema.Object` and return objects built with the constructors. Pass `""` as the label to inherit the model's label.

```go
func (User) SchemaObjects() []schema.Object {
    return []schema.Object{
        schema.UniqueConstraint("", "tenant_id", "slug"),          // composite
        schema.FullText("", []string{"first_name", "last_name"}, ""),
        schema.Vector("", "embedding", 1536, "cosine"),
    }
}
```

| Node constructor | Relationship constructor |
|------------------|--------------------------|
| `UniqueConstraint(label, props...)` | `RelUniqueConstraint(relType, props...)` |
| `NodeKeyConstraint(label, props...)` | `RelKeyConstraint(relType, props...)` |
| `ExistsConstraint(label, prop)` | `RelExistsConstraint(relType, prop)` |
| `FullText(label, props, options)` | `RelFullText(relType, props, options)` |
| `Vector(label, prop, dims, similarity)` | `RelVector(relType, prop, dims, similarity)` |

**Relationship models must use the `Rel*` constructors, and node models the node constructors.** `Walk` reports a mismatch as a `WalkErrors` entry and skips that object.

For `FullText`, `options` is either empty or a complete `OPTIONS { … }` clause.

### 3. Apply at startup

```go
report := schema.Apply(repo,
    schema.Contribution{Models: []any{User{}, MemberOf{}}},
    schema.Contribution{Objects: []schema.Object{schema.UniqueConstraint("Org", "id")}},
)
```

A `Contribution` groups one package's schema. Each package can export its own, and you pass them all to a single `Apply` call. `Models` are walked for tags and `SchemaObjects()`. `Objects` are used as given, so they must have a non-empty label. Prefer `Models`: an object in `Objects` isn't tied to a model, so its label and properties are typed strings that can drift from your queries (see [RECOMMENDED_USAGE.md](RECOMMENDED_USAGE.md#use-struct-tags)).

`Apply` **never panics and never returns an error.** Problems are logged through `log/slog` and collected in the returned `Report`:

| `Report` field | Contents |
|----------------|----------|
| `Edition` | `"enterprise"` or `"community"`. If the edition check fails, it assumes community |
| `Applied` | Names created, or already present |
| `Skipped` | Enterprise-only objects skipped because the server is not Enterprise |
| `Failed` | Objects whose DDL failed, e.g. existing data violates the constraint (`Name`, `Query`, `Err`) |
| `Drift` | Constraints/indexes in the database that no model declares. Reported only, never dropped |
| `WalkErrors` | Declaration problems: no `GetLabel`/`GetRelType` (including methods on a pointer receiver when a value was passed; pass `&User{}`), a `neo` tag without a `json` tag, an unknown directive, or a node/relationship constructor mismatch |

### Naming

Unless an `Object` sets `Name` explicitly, its name is `<Label>_<prop>[_<prop>…]_<kind>`, for example `User_email_unique`, `User_tenant_id_slug_unique`, or `User_embedding_vector`. The label keeps its exact case. Drift detection compares these names, so a constraint created by hand under a different name shows up as drift. To adopt an existing object without renaming it, set `Name` on an escape-hatch `Object`:

```go
o := schema.UniqueConstraint("", "id")
o.Name = "user_id_legacy"
```

### Inspecting without a database

`schema.Walk(models)` returns the `[]Object` that `Apply` would use, plus any errors. `obj.Cypher()` renders the DDL and `obj.Enterprise()` reports the edition requirement. Use these in unit tests to check what a model declares.

## Developing this package

The root package tests are integration tests. They need a live Neo4j instance, and **they wipe the test database** (`MATCH (n) DETACH DELETE n`), so point them at a throwaway database. The `schema` tests run without a database.

Configure the tests with environment variables, or copy [`.env.example`](.env.example) to `.env`. The tests load `.env` if it exists, and it is git-ignored:

| Variable | Notes |
|----------|-------|
| `NEO4J_URI` | Bolt URI |
| `NEO4J_USERNAME` | User |
| `NEO4J_PASSWORD` | Password |
| `NEO4J_TEST_DATABASE` | Optional; defaults to `neo4j` |

```bash
go test ./...          # everything (needs Neo4j)
go test ./schema/...   # schema only, no database
```
