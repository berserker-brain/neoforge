# Recommended usage

The [README](README.md) explains what each part of neoforge does. This guide explains how to put the parts together in a service. If you follow it, your schema, queries and writes all get their labels, relationship types and property names from one place: your model structs.

The whole pattern in short:

1. Create **one repository per database user**, once, when the service starts.
2. Keep your **models in their own package**, separate from the code that writes queries.
3. Declare each node label and each relationship type as a **model struct**. Its `json` tags are the property names, its `neo` tags are the schema, and its `GetLabel()` or `GetRelType()` method gives the name you use in Cypher.
4. Write with **`neoforge.Props`** and **`neoforge.PropsPattern`**, so you never type property names by hand.
5. Read into **row structs**, which are separate from models. Use **`RunReadQuery`** for anything that only reads, and treat **`ErrNoRecords`** as "not found" (404).
6. Declare schema with **struct tags**, and apply it at startup with `schema.Apply`.

The examples below build one small graph: `(:User)-[:MEMBER_OF]->(:Org)`.

## 1. One repository per database user

A `CypherRepository` wraps a driver, and the driver is a connection pool (up to 50 connections; see [`config.go`](config.go)). You don't need to open or close sessions yourself. Every `RunQuery`, `RunReadQuery` and transaction call borrows a connection from the pool and gives it back when it finishes.

So create the repository **once per database user** when the service starts, and pass the same `*CypherRepository` to everything that needs it:

```go
func main() {
    repo := neoforge.NewCypherRepository() // reads NEO4J_* from the environment
    defer repo.Driver.Close(repo.Ctx)

    schema.Apply(repo, models.SchemaContribution())

    users := store.NewUserStore(repo)
    orgs := store.NewOrgStore(repo)
    // ...
}
```

Don't create a repository per request, per store, or per package. Each extra repository opens another pool of connections for the same user, and the server has to keep all of them open.

You only need a second repository when you connect as a **different database user**, for example a read-only user for reporting. Build that one with `neoforge.NewDriver` (see [Manual setup](README.md#manual-setup-newdriver)), and still create it only once.

## 2. Package layout

neoforge doesn't care how you organise your service. The one recommendation is to **put models in their own package**, separate from the package that writes Cypher:

```
models/     model structs (GetLabel / GetRelType, json + neo tags) and the schema manifest
store/      the code that builds and runs queries (or repository/, storage/, …)
```

That way the code that writes queries, the code that applies schema at startup and your tests all import the same definitions, and none of them depends on the others.

## 3. Model structs

A model struct describes **one node label or one relationship type**: its name, its properties and its schema. Every label and every relationship type in your graph should have one.

```go
package models

type User struct {
    ID      string `json:"id"             neo:"key"`
    Email   string `json:"email"          neo:"unique"`
    Name    string `json:"name"`
    Bio     string `json:"bio,omitempty"  neo:"index:text"`
    Created int64  `json:"created"        neo:"index"`
}

func (User) GetLabel() string { return "User" }

type Org struct {
    ID   string `json:"id"   neo:"key"`
    Name string `json:"name" neo:"index"`
}

func (Org) GetLabel() string { return "Org" }
```

Rules:

- **The `json` tag is the Neo4j property name.** `ParseNode`, `Props`, `PropsPattern` and the schema walker all read it, so reads, writes and constraints always agree on the name.
- **Define `GetLabel` / `GetRelType` on a value receiver** (`func (User)`, not `func (*User)`). Then `models.User{}.GetLabel()` works in a query, and both `User{}` and `&User{}` work in the schema manifest.
- **A model is one label.** If a node carries extra labels, read them with a `db:"labels"` field (`Props` skips it).
- **Keep models free of query concerns.** No `key` tags; those belong on row structs (section 5).

### Relationship models instead of a relationship registry

Declare every relationship type as its own model with `GetRelType()`, even one with no properties. Don't keep a separate list or registry of relationship-type strings. A registry is a second source of truth: it can disagree with the schema, and it has no place to describe the relationship's properties.

```go
// MEMBER_OF: User -> Org.
type MemberOf struct {
    Role  string `json:"role"  neo:"exists"`
    Since int64  `json:"since"`
}

func (MemberOf) GetRelType() string { return "MEMBER_OF" }

// FOLLOWS: User -> User. No properties, but it is still a model.
type Follows struct{}

func (Follows) GetRelType() string { return "FOLLOWS" }
```

A short comment saying which labels a relationship connects (`User -> Org`) is the documentation a registry used to give you.

## 4. Writing

### Use the model's label and relationship type in Cypher

Always build names from the model. Don't type `User` or `MEMBER_OF` into a query string:

```go
var (
    userLabel   = models.User{}.GetLabel()
    orgLabel    = models.Org{}.GetLabel()
    memberOfRel = models.MemberOf{}.GetRelType()
)
```

If you rename a label, the schema, the queries and the writes all change together.

### Let `Props` write the properties

`neoforge.Props(model)` turns a model into a `map[string]any` keyed by its `json` tags. Pass it as one parameter instead of listing every property by hand:

```go
type UserStore struct{ repo *neoforge.CypherRepository }

func NewUserStore(repo *neoforge.CypherRepository) *UserStore { return &UserStore{repo: repo} }

func (s *UserStore) Create(u models.User) error {
    q := neoforge.CypherQuery{
        Query:  "CREATE (u:" + userLabel + " $props)",
        Params: map[string]any{"props": neoforge.Props(u)},
    }
    s.repo.RunQuery(&q)
    return q.Error
}
```

Add a field to `User` and every `Create` writes it, with no query changes. You can still add values the server computes:

```go
"CREATE (u:" + userLabel + " $props) SET u.created = timestamp()"
```

### Upsert with `MERGE` and `PropsPattern`

Cypher doesn't accept a map parameter in `MERGE`. `neoforge.PropsPattern(model, prefix, keys...)` renders a map literal and returns the parameters it uses. **Merge on the model's identity** (its `key` or `unique` properties), then set everything else with `Props`:

```go
func (s *UserStore) Upsert(u models.User) error {
    match, params := neoforge.PropsPattern(u, "u", "id") // "{id: $u_id}"
    q := neoforge.CypherQuery{
        Query:  "MERGE (u:" + userLabel + " " + match + ") SET u += $props",
        Params: neoforge.MergeParams(params, map[string]any{"props": neoforge.Props(u)}),
    }
    s.repo.RunQuery(&q)
    return q.Error
}
```

Don't merge on every property (`PropsPattern(u, "u")` with no keys). A changed `Name` would then create a duplicate node instead of updating the existing one.

### Relationships

Relationship models work the same way:

```go
func (s *UserStore) AddToOrg(userID, orgID string, m models.MemberOf) error {
    var rows []struct {
        OrgID string `key:"org_id"`
    }
    q := neoforge.CypherQuery{
        Query: "MATCH (u:" + userLabel + " {id: $userID}), (o:" + orgLabel + " {id: $orgID}) " +
            "CREATE (u)-[:" + memberOfRel + " $props]->(o) " +
            "RETURN o.id AS org_id",
        Params: map[string]any{"userID": userID, "orgID": orgID, "props": neoforge.Props(m)},
        Result: &rows, // EmptyOk is false: no match -> ErrNoRecords
    }
    s.repo.RunQuery(&q)
    return q.Error
}
```

If either node is missing, `MATCH` returns no rows and `CREATE` silently does nothing. Returning a column with `EmptyOk: false` turns that case into `ErrNoRecords`, so the caller can answer 404 instead of reporting success.

### Partial updates

`SET n += $props` writes **every** property in the map. A field without `omitempty` is written even when it's the zero value, so updating from a half-filled model overwrites good data with `""` or `0`. Either:

- write from a complete model (read it, change it, write it back), or
- give properties that may be left unset `omitempty` (or a pointer type with `omitempty`), so `Props` leaves them out when they're empty.

A nil pointer **without** `omitempty` is written as null, and Neo4j removes a property that is set to null. Use that when you mean to clear a property.

### Several writes that must succeed together

Use `RunWriteTransaction`. If any query fails, all of them roll back (see [Transactions](README.md#transactions)).

## 5. Reading

### Row structs are separate from models

A model describes what is stored. A **row struct** describes what one query returns. Rows use `key` tags that match the `RETURN` columns, and can contain models as fields, which are decoded from the nodes and relationships you return:

```go
type UserWithOrgs struct {
    User models.User  `key:"u"`
    Orgs []models.Org `key:"orgs"`
}
```

Keep the two apart:

- A row never gets `neo` tags, `GetLabel` or `GetRelType`, and never goes in the schema manifest.
- A model never gets `key` tags.

Rows can live in the query package or next to the models; that's up to you.

### Use `RunReadQuery` for reads

```go
func (s *UserStore) Get(id string) (UserWithOrgs, error) {
    var rows []UserWithOrgs
    q := neoforge.CypherQuery{
        Query: "MATCH (u:" + userLabel + " {id: $id}) " +
            "OPTIONAL MATCH (u)-[:" + memberOfRel + "]->(o:" + orgLabel + ") " +
            "RETURN u, collect(o) AS orgs",
        Params: map[string]any{"id": id},
        Result: &rows,
    }
    s.repo.RunReadQuery(&q)
    if q.Error != nil {
        return UserWithOrgs{}, q.Error // ErrNoRecords when the user doesn't exist
    }
    return rows[0], nil
}
```

`RunReadQuery` makes the server reject any write in the query, and in a cluster it sends the query to a read replica instead of the leader. Use `RunQuery` only for queries that write. The same applies to transactions: use `RunReadTransaction` when several reads need to see the same data, and `RunWriteTransaction` when there are writes. `RunQuickQuery` runs in write mode, so for reads prefer a `CypherQuery` with `RunReadQuery`.

### `ErrNoRecords` means "not found"

Choose `EmptyOk` based on what zero rows means for that query:

| Query | `EmptyOk` | Zero rows means |
|-------|-----------|-----------------|
| Fetch one thing by ID (`Get`, `AddToOrg` above) | `false` (default) | It doesn't exist: `ErrNoRecords` |
| List or search (`ListMembers`, `Search`) | `true` | An empty list. That's a normal answer, not an error |

Then map `ErrNoRecords` to a 404 once, at the edge of your service:

```go
u, err := users.Get(id)
switch {
case errors.Is(err, neoforge.ErrNoRecords):
    http.Error(w, "user not found", http.StatusNotFound)
    return
case err != nil:
    slog.Error("get user", "err", err)
    http.Error(w, "internal error", http.StatusInternalServerError)
    return
}
```

`errors.Is` also works on errors returned from a transaction, because neoforge wraps the failing query's error.

## 6. Schema

### Use struct tags

Declare constraints and indexes with `neo` tags on the model fields, as in the examples above. The label comes from `GetLabel()` / `GetRelType()` and the property from the `json` tag. The constraint, the queries and the writes therefore can't disagree about either one. See the [tag table](README.md#1-declare-schema-on-your-models) for every directive.

For what a single-field tag can't express (composite constraints, full-text and vector indexes), implement `SchemaObjects()` **on the model** and leave the label empty so it is inherited:

```go
func (User) SchemaObjects() []schema.Object {
    return []schema.Object{
        schema.FullText("", []string{"name", "bio"}, ""),
    }
}
```

**Avoid `Contribution.Objects`.** An object passed there is not attached to a model: you type its label and properties as strings, which is exactly the duplication this guide is trying to remove. If you find yourself needing it, the label probably needs a model.

`key`, `exists` and `type` constraints (and every relationship constraint) need Neo4j Enterprise. On Community, `Apply` skips them and lists them in `Report.Skipped`.

### One manifest per models package

List every model in one place and export it as a `Contribution`:

```go
package models

import "github.com/berserker-brain/neoforge/schema"

// SchemaModels lists every model that declares schema. Add each new model here.
var SchemaModels = []any{
    User{},
    Org{},
    MemberOf{},
    Follows{},
}

func SchemaContribution() schema.Contribution {
    return schema.Contribution{Models: SchemaModels}
}
```

### Apply at startup, and check the report in tests

`schema.Apply` is safe to call on every boot: it only creates objects that are missing, and never drops anything. It also never fails the boot; problems are logged. In tests, be strict, so that a bad tag or a constraint your test data violates fails the run instead of only producing a log line:

```go
func applySchema(t *testing.T, repo *neoforge.CypherRepository) {
    report := schema.Apply(repo, models.SchemaContribution())
    if len(report.WalkErrors) > 0 {
        t.Fatalf("model declaration errors: %v", report.WalkErrors)
    }
    if len(report.Failed) > 0 {
        t.Fatalf("schema objects failed to apply: %+v", report.Failed)
    }
}
```

Run your tests against the **same edition as production**. Otherwise Enterprise-only constraints are skipped and your tests check less than production enforces.

## Checklists

**Adding a node label**

1. Add a model struct in the models package: `json` tags, `neo` tags, and `GetLabel()` on a value receiver.
2. Add it to `SchemaModels`.
3. In queries, use `models.X{}.GetLabel()` and write with `Props` / `PropsPattern`.

**Adding a relationship type**

1. Add a model struct with `GetRelType()` on a value receiver, even with no properties. Note which labels it connects.
2. Add it to `SchemaModels`.
3. In queries, use `models.X{}.GetRelType()` and write its properties with `Props`.

**Things to avoid**

- More than one repository for the same database user.
- Label or relationship-type strings typed into queries, or kept in a registry.
- Hand-written property lists in `CREATE` / `SET` when a model exists.
- `MERGE` on every property instead of the identity.
- `RunQuery` for a query that only reads.
- `neo` tags or `GetLabel` on row structs, and `key` tags on models.
- `Contribution.Objects` for schema that belongs on a model.
