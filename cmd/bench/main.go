package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

type accountResp struct {
	ID string `json:"id"`
}

type balanceResp struct {
	DerivedBalanceMinor int64 `json:"derived_balance_minor"`
	BalanceDriftMinor   int64 `json:"balance_drift_minor"`
}

type auditResp struct {
	Valid          bool  `json:"valid"`
	EntriesChecked int64 `json:"entries_checked"`
}

func main() {
	baseURL := flag.String("url", "http://localhost:8080", "Ledger server base URL")
	concurrency := flag.Int("concurrency", 64, "Number of concurrent workers")
	totalTx := flag.Int("transfers", 600, "Total concurrent transfers to execute")
	flag.Parse()

	client := &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        256,
			MaxIdleConnsPerHost: 256,
			IdleConnTimeout:     30 * time.Second,
		},
	}

	mustPost := func(path string, body any, idempKey string) []byte {
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, *baseURL+path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		if idempKey != "" {
			req.Header.Set("Idempotency-Key", idempKey)
		}
		resp, err := client.Do(req)
		if err != nil {
			fmt.Fprintf(os.Stderr, "POST %s failed: %v\n", path, err)
			os.Exit(1)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
			fmt.Fprintf(os.Stderr, "POST %s returned %d: %s\n", path, resp.StatusCode, b)
			os.Exit(1)
		}
		return b
	}

	// Setup Treasury + 6 USD wallets.
	var treasury accountResp
	_ = json.Unmarshal(mustPost("/v1/accounts", map[string]any{
		"name": "bench-treasury", "account_type": "ASSET", "currency": "USD",
	}, ""), &treasury)

	const numWallets = 6
	const initialEach = int64(10_000_000)
	wallets := make([]accountResp, numWallets)
	runID := time.Now().UnixNano()
	for i := 0; i < numWallets; i++ {
		_ = json.Unmarshal(mustPost("/v1/accounts", map[string]any{
			"name": fmt.Sprintf("bench-wallet-%d", i), "account_type": "LIABILITY", "currency": "USD",
		}, ""), &wallets[i])

		mustPost("/v1/transactions", map[string]any{
			"reference": "BENCH-SEED",
			"legs": []map[string]any{
				{"account_id": treasury.ID, "currency": "USD", "direction": "DEBIT", "amount_minor": initialEach},
				{"account_id": wallets[i].ID, "currency": "USD", "direction": "CREDIT", "amount_minor": initialEach},
			},
		}, fmt.Sprintf("bench-seed-%d-%d", runID, i))
	}

	jobs := make(chan int, *totalTx)
	for i := 0; i < *totalTx; i++ {
		jobs <- i
	}
	close(jobs)

	latencies := make([]time.Duration, *totalTx)
	var failed atomic.Int64
	var wg sync.WaitGroup
	gate := make(chan struct{})

	start := time.Now()
	for w := 0; w < *concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-gate
			for idx := range jobs {
				from := wallets[idx%numWallets]
				to := wallets[(idx+1)%numWallets]
				if idx%2 == 1 {
					from, to = to, from
				}
				amount := int64(100 + (idx % 500))
				t0 := time.Now()
				raw, _ := json.Marshal(map[string]any{
					"reference": fmt.Sprintf("BENCH-%d", idx),
					"legs": []map[string]any{
						{"account_id": from.ID, "currency": "USD", "direction": "DEBIT", "amount_minor": amount},
						{"account_id": to.ID, "currency": "USD", "direction": "CREDIT", "amount_minor": amount},
					},
				})
				req, _ := http.NewRequest(http.MethodPost, *baseURL+"/v1/transactions", bytes.NewReader(raw))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Idempotency-Key", fmt.Sprintf("bench-tx-%d-%d", runID, idx))
				resp, err := client.Do(req)
				latencies[idx] = time.Since(t0)
				if err != nil {
					failed.Add(1)
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusCreated {
					failed.Add(1)
				}
			}
		}()
	}

	close(gate)
	wg.Wait()
	elapsed := time.Since(start)

	// Verify conservation & zero drift.
	var totalBal int64
	for _, w := range wallets {
		resp, err := client.Get(*baseURL + "/v1/accounts/" + w.ID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "get balance failed: %v\n", err)
			os.Exit(1)
		}
		var b balanceResp
		_ = json.NewDecoder(resp.Body).Decode(&b)
		resp.Body.Close()
		if b.BalanceDriftMinor != 0 {
			fmt.Fprintf(os.Stderr, "DRIFT DETECTED on %s: %d\n", w.ID, b.BalanceDriftMinor)
			os.Exit(1)
		}
		totalBal += b.DerivedBalanceMinor
	}
	expectedTotal := int64(numWallets) * initialEach
	if totalBal != expectedTotal {
		fmt.Fprintf(os.Stderr, "CONSERVATION FAILED: got %d want %d\n", totalBal, expectedTotal)
		os.Exit(1)
	}

	auditHttpResp, err := client.Get(*baseURL + "/v1/audit/verify")
	if err != nil {
		fmt.Fprintf(os.Stderr, "audit verify failed: %v\n", err)
		os.Exit(1)
	}
	var audit auditResp
	_ = json.NewDecoder(auditHttpResp.Body).Decode(&audit)
	auditHttpResp.Body.Close()
	if !audit.Valid {
		fmt.Fprintf(os.Stderr, "AUDIT CHAIN INVALID\n")
		os.Exit(1)
	}

	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p50 := latencies[len(latencies)*50/100]
	p95 := latencies[len(latencies)*95/100]
	p99 := latencies[len(latencies)*99/100]

	fmt.Printf("Benchmark complete:\n")
	fmt.Printf("  Transfers:     %d (concurrency=%d, failed=%d)\n", *totalTx, *concurrency, failed.Load())
	fmt.Printf("  Elapsed:       %s\n", elapsed.Round(time.Millisecond))
	fmt.Printf("  Throughput:    %.1f tx/sec\n", float64(*totalTx)/elapsed.Seconds())
	fmt.Printf("  Latency p50:   %s\n", p50.Round(time.Microsecond))
	fmt.Printf("  Latency p95:   %s\n", p95.Round(time.Microsecond))
	fmt.Printf("  Latency p99:   %s\n", p99.Round(time.Microsecond))
	fmt.Printf("  Ledger Drift:  0 minor units\n")
	fmt.Printf("  Audit Chain:   valid (%d entries verified)\n", audit.EntriesChecked)
}
