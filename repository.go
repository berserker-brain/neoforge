package neoforge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
)

type CypherRepository struct {
	Driver   neo4j.DriverWithContext
	Ctx      context.Context
	Database string
}

// RunQuery runs a single auto-commit query in write mode. Use it for queries
// that write; use RunReadQuery for queries that only read.
func (cr *CypherRepository) RunQuery(cypher *CypherQuery) {
	cr.executeQuery(cypher, neo4j.ExecuteQueryWithWritersRouting())
}

// RunReadQuery runs a single auto-commit query in read mode. The server rejects
// any write in the query, and in a cluster the query is routed to followers or
// read replicas instead of the leader.
func (cr *CypherRepository) RunReadQuery(cypher *CypherQuery) {
	cr.executeQuery(cypher, neo4j.ExecuteQueryWithReadersRouting())
}

func (cr *CypherRepository) executeQuery(cypher *CypherQuery, routing neo4j.ExecuteQueryConfigurationOption) {
	result, err := neo4j.ExecuteQuery(
		cr.Ctx, cr.Driver,
		cypher.Query,
		cypher.Params,
		neo4j.EagerResultTransformer,
		neo4j.ExecuteQueryWithDatabase(cr.Database),
		routing,
	)

	cr.parseNeo4jResults(result, err, cypher)
}

// RunReadTransaction runs every query in readTransaction, in order, inside a
// single managed read transaction. If any query fails, the transaction is
// rolled back, OnRollback (if set) is called, and the error is returned. On
// success OnCommit (if set) is called.
func (cr *CypherRepository) RunReadTransaction(readTransaction *CypherTransaction) error {
	return cr.runTransaction(readTransaction, false)
}

// RunWriteTransaction is RunReadTransaction for a managed write transaction.
func (cr *CypherRepository) RunWriteTransaction(writeTransaction *CypherTransaction) error {
	return cr.runTransaction(writeTransaction, true)
}

func (cr *CypherRepository) runTransaction(transaction *CypherTransaction, write bool) error {
	session := cr.Driver.NewSession(cr.Ctx, neo4j.SessionConfig{
		DatabaseName: cr.Database,
	})
	defer session.Close(cr.Ctx)

	var err error
	if write {
		_, err = session.ExecuteWrite(cr.Ctx, cr.basicTransaction(transaction))
	} else {
		_, err = session.ExecuteRead(cr.Ctx, cr.basicTransaction(transaction))
	}

	if err != nil {
		if transaction.OnRollback != nil {
			transaction.OnRollback()
		}
		return transactionError(transaction, err)
	}

	if transaction.OnCommit != nil {
		transaction.OnCommit()
	}
	return session.Close(cr.Ctx)
}

func (cr *CypherRepository) basicTransaction(transaction *CypherTransaction) func(tx neo4j.ManagedTransaction) (any, error) {
	return func(tx neo4j.ManagedTransaction) (any, error) {
		// The driver may retry this function; clear errors from a previous attempt.
		for _, cypher := range transaction.Queries {
			cypher.Error = nil
		}
		for _, cypher := range transaction.Queries {
			result, err := tx.Run(cr.Ctx, cypher.Query, cypher.Params)
			if err != nil {
				cypher.Error = cr.parseNeo4jError(err)
				return nil, err
			}

			keys, err := result.Keys()
			if err != nil {
				cypher.Error = cr.parseNeo4jError(err)
				return nil, err
			}

			records, err := result.Collect(cr.Ctx)
			if err != nil {
				cypher.Error = cr.parseNeo4jError(err)
				return nil, err
			}

			summary, err := result.Consume(cr.Ctx)
			if err != nil {
				cypher.Error = cr.parseNeo4jError(err)
				return nil, err
			}

			cr.parseNeo4jResults(
				&neo4j.EagerResult{
					Keys:    keys,
					Records: records,
					Summary: summary,
				}, err, cypher)

			if cypher.Error != nil {
				return nil, cypher.Error
			}
		}
		return nil, nil
	}
}

// transactionError points at the query that failed, if any. The query's own
// error is wrapped so errors.Is / errors.As still work.
func transactionError(transaction *CypherTransaction, err error) error {
	for i, cypher := range transaction.Queries {
		if cypher.Error != nil {
			return fmt.Errorf("%w (transaction query %d of %d)", cypher.Error, i+1, len(transaction.Queries))
		}
	}
	return fmt.Errorf("neoforge: transaction failed: %w", err)
}

// parseNeo4jError prefixes Neo4j errors, adding a short category for common
// client errors. The original error is wrapped, so errors.As with
// *neo4j.Neo4jError still works.
func (cr *CypherRepository) parseNeo4jError(err error) error {
	if err == nil {
		return nil
	}

	msg := err.Error()
	var category string
	switch {
	case strings.Contains(msg, "Neo.ClientError.Statement.SyntaxError"):
		category = "syntax error"
	case strings.Contains(msg, "Neo.ClientError.Schema.ConstraintValidationFailed"):
		category = "constraints failed"
	case strings.Contains(msg, "Neo.ClientError.Statement.ParameterMissing"):
		category = "missing parameters (pass them in CypherQuery.Params)"
	case strings.Contains(msg, "Neo.ClientError.Statement.AccessMode"):
		category = "write in read mode (use RunQuery or RunWriteTransaction for queries that write)"
	default:
		return fmt.Errorf("neoforge: %w", err)
	}

	attrs := []any{"category", category, "err", err}
	var neoErr *neo4j.Neo4jError
	if errors.As(err, &neoErr) {
		attrs = append(attrs, "code", neoErr.Code)
	}
	slog.Warn("neoforge: query failed", attrs...)

	return fmt.Errorf("neoforge: %s: %w", category, err)
}

func (cr *CypherRepository) parseNeo4jResults(result *neo4j.EagerResult, err error, cypher *CypherQuery) {
	cypher.Error = cr.parseNeo4jError(err)
	if cypher.Error != nil {
		return
	}

	cypher.ParseResult(result)

	cypher.Stats = &Stats{}
	cypher.Stats.FromResultSummary(result.Summary)
}
