// Command payconcur drives one task's checkout concurrently and reports what
// actually happened. It exists to verify the (payer, task) lock and the
// active_task_id unique index together:
//
//	go run ./tools/payconcur -n 10
//
// Expected: every request either creates the same order or is rejected, and the
// database ends up with exactly one PENDING order for the task.
package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"
)

type client struct {
	base string
	http *http.Client
}

func main() {
	base := flag.String("base", "http://127.0.0.1:8087", "gateway base URL")
	concurrency := flag.Int("n", 10, "concurrent checkout attempts")
	flag.Parse()

	c := &client{
		base: *base,
		http: &http.Client{
			Timeout: 20 * time.Second,
			Transport: &http.Transport{
				// 默认 MaxIdleConnsPerHost 是 2，会把并发请求串行化，
				// 测出来的“锁生效”其实是连接池生效。
				MaxIdleConnsPerHost: 100,
				MaxConnsPerHost:     100,
			},
		},
	}

	suffix := time.Now().UnixNano()
	email := fmt.Sprintf("payconcur-%d@example.com", suffix)
	const password = "Probe#2026pass"

	if err := c.post("/api/v1/auth/register", "",
		map[string]any{"email": email, "password": password, "name": "Pay Concurrency"}, nil); err != nil {
		fail("register", err)
	}
	var auth struct {
		AccessToken string `json:"access_token"`
		User        struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	if err := c.post("/api/v1/auth/login", "",
		map[string]any{"email": email, "password": password}, &auth); err != nil {
		fail("login", err)
	}
	if auth.AccessToken == "" {
		fail("login", fmt.Errorf("empty access token"))
	}
	fmt.Printf("user=%s\n", auth.User.ID)

	task := map[string]any{
		"title":                "Pay concurrency probe",
		"type":                 "DELIVERY",
		"pickup":               "PointA",
		"destination":          "PointB",
		"quoted_amount_fen":    1000,
		"pickup_location":      map[string]any{"latitude": 25.274, "longitude": 110.290},
		"destination_location": map[string]any{"latitude": 25.284, "longitude": 110.300},
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := c.post("/api/v1/tasks", auth.AccessToken, task, &created); err != nil {
		fail("create task", err)
	}
	fmt.Printf("task=%s\n", created.ID)

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		status  = map[int]int{}
		orders  = map[string]int{}
		samples = map[string]string{}
	)
	start := time.Now()
	for i := 0; i < *concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, body := c.postRaw("/api/v1/tasks/"+created.ID+"/payment", auth.AccessToken,
				map[string]any{"provider": "MOCK"})
			mu.Lock()
			defer mu.Unlock()
			status[code]++
			var parsed struct {
				Payment struct {
					ID string `json:"id"`
				} `json:"payment"`
				Error string `json:"error"`
			}
			if err := json.Unmarshal(body, &parsed); err == nil && parsed.Payment.ID != "" {
				orders[parsed.Payment.ID]++
			}
			if len(samples) < 3 {
				samples[fmt.Sprintf("%d", code)] = trim(string(body), 160)
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)

	fmt.Printf("\nrequests=%d elapsed=%s\n", *concurrency, elapsed.Round(time.Millisecond))
	printCounts("http status", status)
	printCounts("distinct order ids", orders)
	fmt.Println("\nsamples:")
	keys := make([]string, 0, len(samples))
	for key := range samples {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		fmt.Printf("  [%s] %s\n", key, samples[key])
	}
}

func (c *client) post(path, token string, body any, out any) error {
	code, raw := c.postRaw(path, token, body)
	if code < 200 || code >= 300 {
		return fmt.Errorf("status %d: %s", code, trim(string(raw), 200))
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func (c *client) postRaw(path, token string, body any) (int, []byte) {
	payload, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, c.base+path, bytes.NewReader(payload))
	if err != nil {
		return 0, []byte(err.Error())
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return 0, []byte(err.Error())
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, raw
}

func printCounts[K cmp.Ordered](label string, values map[K]int) {
	keys := make([]K, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		fmt.Printf("%s %v: %d\n", label, key, values[key])
	}
	fmt.Printf("%s total distinct=%d\n", label, len(keys))
}

func trim(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit] + "..."
}

func fail(step string, err error) {
	fmt.Fprintf(os.Stderr, "%s failed: %v\n", step, err)
	os.Exit(1)
}
