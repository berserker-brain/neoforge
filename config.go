package neoforge

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
	"github.com/neo4j/neo4j-go-driver/v5/neo4j/config"
)

// NewCypherRepository builds a CypherRepository from the NEO4J_URI,
// NEO4J_USERNAME, NEO4J_PASSWORD, and NEO4J_DATABASE environment variables. It
// panics if any of them are empty.
func NewCypherRepository() *CypherRepository {
	uri := os.Getenv("NEO4J_URI")
	username := os.Getenv("NEO4J_USERNAME")
	password := os.Getenv("NEO4J_PASSWORD")
	database := os.Getenv("NEO4J_DATABASE")

	var missing []string
	for _, v := range []struct{ name, value string }{
		{"NEO4J_URI", uri},
		{"NEO4J_USERNAME", username},
		{"NEO4J_PASSWORD", password},
		{"NEO4J_DATABASE", database},
	} {
		if v.value == "" {
			missing = append(missing, v.name)
		}
	}
	if len(missing) > 0 {
		panic(fmt.Sprintf("neoforge: NewCypherRepository: missing required environment variables: %s", strings.Join(missing, ", ")))
	}

	driver, ctx := NewDriver(uri, username, password)

	return &CypherRepository{
		Driver:   driver,
		Ctx:      ctx,
		Database: database,
	}
}

func NewDriver(uri string, username string, password string) (neo4j.DriverWithContext, context.Context) {
	ctx := context.Background()
	config := func(conf *config.Config) {
		conf.MaxConnectionLifetime = 60 * time.Minute
		conf.MaxConnectionPoolSize = 50
		conf.ConnectionAcquisitionTimeout = 5 * time.Second
		conf.SocketConnectTimeout = 5 * time.Second
		conf.SocketKeepalive = true
	}

	driver, err := neo4j.NewDriverWithContext(uri, neo4j.BasicAuth(username, password, ""), config)
	if err != nil {
		panic(fmt.Errorf("neoforge: creating Neo4j driver for %q (check the URI scheme, e.g. neo4j://host:7687): %w", redactURI(uri), err))
	}

	// Deliberately not fatal: the service should boot even if Neo4j is down.
	if err := verifyConnectivity(driver, ctx); err != nil {
		slog.Error("neoforge: could not reach Neo4j; continuing, queries will fail until it is reachable",
			"uri", redactURI(uri), "err", err)
	}

	return driver, ctx
}

func verifyConnectivity(driver neo4j.DriverWithContext, ctx context.Context) error {
	err := driver.VerifyConnectivity(ctx)

	// if err != nil && retriesLeft > 0 {
	// 	retriesLeft--
	// 	return verifyConnectivity(driver, ctx, retriesLeft)
	// }

	return err
}

// redactURI strips any user info from a connection URI before it is logged.
func redactURI(uri string) string {
	u, err := url.Parse(uri)
	if err != nil || u.User == nil {
		return uri
	}
	u.User = nil
	return u.String()
}
