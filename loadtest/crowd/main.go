// Crowd sends simulated shoppers to an event's waiting room: they arrive at once, wait in line,
// "shop" for a few seconds once they are let in, and leave. It prints the line as it moves.
//
//	JWT_SECRET=<the server's> go run ./loadtest/crowd -event <id> -people 200
//
// The people exist only as signed tokens, so nothing is left behind in the database. Turn the
// event's waiting room on first (admin page). A server behind Cloudflare sees one IP for all of
// them and allows it 1000 requests a minute: use -people 40 there.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/rand"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"event-ticketing-system/internal/models"
	"event-ticketing-system/pkg/jwt"

	"github.com/google/uuid"
)

func main() {
	base := flag.String("base", "http://localhost:8080", "server")
	event := flag.String("event", "", "event ID")
	people := flag.Int("people", 200, "how many people arrive")
	shop := flag.Duration("shop", 10*time.Second, "longest time someone takes to choose")
	flag.Parse()
	secret := os.Getenv("JWT_SECRET")
	if *event == "" || secret == "" {
		log.Fatal("-event and JWT_SECRET are required")
	}
	url := *base + "/api/v1/events/" + *event + "/waiting-room"
	client := &http.Client{Timeout: 15 * time.Second}

	var waiting, inside, most, done, failed atomic.Int64
	var wg sync.WaitGroup
	start := time.Now()
	for i := range *people {
		token, err := jwt.GenerateToken(uuid.New(), "crowd@example.com", "user", secret, 1)
		if err != nil {
			log.Fatal(err)
		}
		call := func(method string) (*models.WaitingRoomStatus, error) {
			req, err := http.NewRequestWithContext(context.Background(), method, url, nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("CF-Connecting-IP", fmt.Sprintf("10.0.%d.%d", i/250, i%250)) // Cloudflare overwrites it
			resp, err := client.Do(req)
			if err != nil {
				return nil, err
			}
			defer resp.Body.Close()
			switch resp.StatusCode {
			case http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound:
				log.Fatalf("%s %s: %s (wrong -event or JWT_SECRET?)", method, url, resp.Status)
			}
			if resp.StatusCode >= 300 {
				return nil, fmt.Errorf("%s: %s", method, resp.Status)
			}
			status := &models.WaitingRoomStatus{}
			if resp.StatusCode == http.StatusOK {
				err = json.NewDecoder(resp.Body).Decode(status)
			}
			return status, err
		}
		waiting.Add(1)
		wg.Go(func() {
			for {
				status, err := call(http.MethodPost)
				if err != nil {
					failed.Add(1) // e.g. rate limited: keep trying, like a browser does
				} else if status.Admitted {
					break
				}
				time.Sleep(3 * time.Second)
			}
			waiting.Add(-1)
			for now := inside.Add(1); ; { // remember the most people ever inside
				if old := most.Load(); now <= old || most.CompareAndSwap(old, now) {
					break
				}
			}
			time.Sleep(time.Second + time.Duration(rand.Int63n(int64(*shop))))
			inside.Add(-1)
			if _, err := call(http.MethodDelete); err != nil {
				failed.Add(1) // their pass runs out by itself
			}
			done.Add(1)
		})
	}

	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()
	report := func() {
		fmt.Printf("%4.0fs  waiting %-4d inside %-4d done %-4d failed requests %d\n",
			time.Since(start).Seconds(), waiting.Load(), inside.Load(), done.Load(), failed.Load())
	}
	for {
		select {
		case <-finished:
			report()
			fmt.Printf("Everyone got a turn. At most %d were inside at once.\n", most.Load())
			return
		case <-time.After(2 * time.Second):
			report()
		}
	}
}
