package database

import (
	"io"
	"net"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"event-ticketing-system/internal/config"
)

// fakeReplica forwards connections to the test database until it is cut off.
type fakeReplica struct {
	net.Listener
	mu    sync.Mutex
	conns []net.Conn
	total int
}

func startFakeReplica(t *testing.T, address, target string) *fakeReplica {
	t.Helper()
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	r := &fakeReplica{Listener: listener}
	t.Cleanup(r.cutOff)
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			r.mu.Lock()
			r.conns = append(r.conns, client)
			r.total++
			r.mu.Unlock()
			if target == "" {
				continue // accepts, and never answers
			}
			server, err := net.Dial("tcp", target)
			if err != nil {
				client.Close()
				continue
			}
			go func() { io.Copy(server, client); server.Close() }()
			go func() { io.Copy(client, server); client.Close() }()
		}
	}()
	return r
}

func (r *fakeReplica) cutOff() {
	r.Close()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, conn := range r.conns {
		conn.Close()
	}
}

func (r *fakeReplica) connections() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.total
}

// TestReadsFallBackToPrimary: reads keep working when the replica dies under a running server,
// when it is down or silent at startup, and they use it again once it is back.
// Run: TEST_DATABASE_URL=postgres://... go test ./internal/database -v
func TestReadsFallBackToPrimary(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	primary, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	connect := func(t *testing.T, replicaAddress string) {
		t.Helper()
		replica := *primary
		replica.Host = replicaAddress
		if err := Connect(&config.Config{Database: config.DatabaseConfig{URL: dsn, ReadURL: replica.String()}}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { Close(); DB, ReadDB = nil, nil })
	}
	readsWork := func(t *testing.T, when string) {
		t.Helper()
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				var one int
				if err := GetReadDB().QueryRow(`SELECT 1 FROM (SELECT pg_sleep(0.01)) s`).Scan(&one); err != nil {
					t.Errorf("%s: %v", when, err)
				}
			})
		}
		wg.Wait()
	}

	t.Run("dies while running, then comes back", func(t *testing.T) {
		replica := startFakeReplica(t, "127.0.0.1:0", primary.Host)
		address := replica.Addr().String()
		connect(t, address)
		readsWork(t, "replica up")
		if replica.connections() == 0 {
			t.Fatal("reads didn't use the replica")
		}
		replica.cutOff()
		time.Sleep(50 * time.Millisecond)
		readsWork(t, "replica down")

		back := startFakeReplica(t, address, primary.Host)
		GetReadDB().SetMaxIdleConns(0) // stand in for ConnMaxLifetime, which replaces them within minutes
		readsWork(t, "replica back")
		if back.connections() == 0 {
			t.Error("reads didn't return to the replica")
		}
	})
	t.Run("silent at startup", func(t *testing.T) {
		start := time.Now()
		connect(t, startFakeReplica(t, "127.0.0.1:0", "").Addr().String())
		readsWork(t, "replica silent")
		if took := time.Since(start); took > 15*time.Second {
			t.Errorf("took %v", took)
		}
	})
}
