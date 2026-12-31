package database

import (
	"context"
	"database/sql/driver"
	"fmt"
	"log"
	"strings"

	"github.com/lib/pq"
)

// readConnector opens the read pool's connections: to the replica or, when it can't be reached, to
// the primary, so reads go on without it. The pool replaces its connections within minutes
// (ConnMaxLifetime), and that is when reads return to a replica that is back.
type readConnector struct {
	replica, primary driver.Connector
}

func newReadConnector(replicaDSN, primaryDSN string) (driver.Connector, error) {
	if strings.HasPrefix(replicaDSN, "postgres://") || strings.HasPrefix(replicaDSN, "postgresql://") {
		var err error
		if replicaDSN, err = pq.ParseURL(replicaDSN); err != nil {
			return nil, fmt.Errorf("replica URL: %w", err)
		}
	}
	// Without a limit, a replica that accepts connections but never answers blocks reads forever.
	// A sleeping Neon replica can need about 3 seconds to wake up.
	// It comes first, so a connect_timeout of the DSN's own wins.
	replica, err := pq.NewConnector("connect_timeout=5 " + replicaDSN)
	if err != nil {
		return nil, fmt.Errorf("replica: %w", err)
	}
	primary, err := pq.NewConnector(primaryDSN)
	if err != nil {
		return nil, fmt.Errorf("primary: %w", err)
	}
	return &readConnector{replica: replica, primary: primary}, nil
}

func (c *readConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.replica.Connect(ctx)
	if err == nil {
		return conn, nil
	}
	log.Printf("Warning: read replica unavailable, reading from the primary: %v", err)
	return c.primary.Connect(ctx)
}

func (c *readConnector) Driver() driver.Driver {
	return c.primary.Driver()
}
