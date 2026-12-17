package neoforge

import (
	"errors"
	"testing"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
	"github.com/stretchr/testify/assert"
)

func TestParseNeo4jErrorKeepsErrorChain(t *testing.T) {
	cr := &CypherRepository{}
	raw := &neo4j.Neo4jError{Code: "Neo.ClientError.Statement.SyntaxError", Msg: "bad"}

	err := cr.parseNeo4jError(raw)
	assert.ErrorContains(t, err, "neoforge: syntax error: ")
	var neoErr *neo4j.Neo4jError
	assert.True(t, errors.As(err, &neoErr), "errors.As must reach the *neo4j.Neo4jError")
	assert.Equal(t, "Neo.ClientError.Statement.SyntaxError", neoErr.Code)

	other := errors.New("boom")
	assert.True(t, errors.Is(cr.parseNeo4jError(other), other))
	assert.EqualError(t, cr.parseNeo4jError(other), "neoforge: boom")
}

func TestTransactionErrorNamesFailingQuery(t *testing.T) {
	qErr := errors.New("neoforge: syntax error: x")
	tx := &CypherTransaction{Queries: []*CypherQuery{{}, {Error: qErr}, {}}}

	err := transactionError(tx, errors.New("driver"))
	assert.EqualError(t, err, "neoforge: syntax error: x (transaction query 2 of 3)")
	assert.True(t, errors.Is(err, qErr))

	err = transactionError(&CypherTransaction{Queries: []*CypherQuery{{}}}, errors.New("commit failed"))
	assert.EqualError(t, err, "neoforge: transaction failed: commit failed")
}

func TestRedactURI(t *testing.T) {
	assert.Equal(t, "neo4j://host:7687", redactURI("neo4j://user:secret@host:7687"))
	assert.Equal(t, "neo4j://host:7687", redactURI("neo4j://host:7687"))
}
