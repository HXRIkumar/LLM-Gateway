// Measures what a gateway adds to a request, against a fake model server that answers at a fixed pace.
//
//	go run ./bench -serve :9000                                   the fake model server
//	go run ./bench -users 64 direct=http://localhost:9000/v1 go=http://localhost:8080/v1
//	go run ./bench -users 64 -for 2m url=http://localhost:8080/v1
//
// By default every URL gets the same load, in turns, so that a change in the machine's mood hits all
// of them. With -for, each user asks the first URL again and again, and the table shows how the
// answers change over time, for example while servers are being added or killed.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	firstToken = 100 * time.Millisecond
	perToken   = 10 * time.Millisecond
	tokens     = 40
)

// serve plays a model server that can work on a number of answers at a time and lets the others wait,
// as a GPU does. It invents its answers: only its timing means anything.
func serve(addr string, slots int, ctx context.Context) error {
	free := make(chan struct{}, slots)
	http.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	http.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case free <- struct{}{}:
			defer func() { <-free }()
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flush := w.(http.Flusher).Flush
		start := time.Now()
		for i := range tokens {
			time.Sleep(time.Until(start.Add(firstToken + time.Duration(i)*perToken)))
			fmt.Fprint(w, "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"fake\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"word \"},\"finish_reason\":null}]}\n\n")
			flush()
		}
		fmt.Fprint(w, "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"fake\",\"choices\":[],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":40,\"total_tokens\":1040}}\n\ndata: [DONE]\n\n")
	})
	server := &http.Server{Addr: addr}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-ctx.Done()
		_ = server.Shutdown(context.Background())
	}()
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-drained
	return nil
}

type sample struct {
	first, total time.Duration
	tokens       int
}

func ask(client *http.Client, url, key string, request func() []byte) (sample, error) {
	req, _ := http.NewRequest(http.MethodPost, url+"/chat/completions", bytes.NewReader(request()))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return sample{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return sample{}, fmt.Errorf("status %d", resp.StatusCode)
	}
	var s sample
	for lines := bufio.NewScanner(resp.Body); lines.Scan(); {
		data, ok := strings.CutPrefix(lines.Text(), "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *struct {
				Tokens int `json:"completion_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return s, err
		}
		if s.first == 0 && len(chunk.Choices) > 0 && chunk.Choices[0].Delta.Content != "" {
			s.first = time.Since(start)
		}
		if chunk.Usage != nil {
			s.tokens = chunk.Usage.Tokens
		}
	}
	s.total = time.Since(start)
	if s.first == 0 || s.tokens != tokens {
		return s, fmt.Errorf("got %d of %d tokens", s.tokens, tokens)
	}
	return s, nil
}

// soak keeps a number of users asking for a while and reports each window as it ends.
func soak(client *http.Client, url, key string, request func() []byte, users int, total, window time.Duration) (failed int) {
	type result struct {
		at time.Duration
		s  sample
		e  error
	}
	results := make(chan result, 1024)
	start := time.Now()
	var wg sync.WaitGroup
	for range users {
		wg.Go(func() {
			for time.Since(start) < total {
				s, err := ask(client, url, key, request)
				results <- result{time.Since(start), s, err}
			}
		})
	}
	go func() { wg.Wait(); close(results) }()
	first := func(s sample) time.Duration { return s.first }
	fmt.Printf("%d users, first token in milliseconds\n%8s %7s %7s %9s %9s %9s\n", users, "until", "ok", "failed", "p50", "p95", "tokens/s")
	line := func(label string, ok []sample, bad int, over time.Duration) {
		if len(ok) == 0 {
			fmt.Printf("%8s %7d %7d\n", label, 0, bad)
			return
		}
		fmt.Printf("%8s %7d %7d %9.0f %9.0f %9.0f\n", label, len(ok), bad, percentile(ok, .5, first), percentile(ok, .95, first), float64(len(ok)*tokens)/over.Seconds())
	}
	var all, ok []sample
	bad, end := 0, window
	reasons := map[string]int{}
	for r := range results {
		for r.at > end && end < total {
			line(end.String(), ok, bad, window)
			ok, bad, end = nil, 0, end+window
		}
		if r.e != nil {
			bad++
			failed++
			reasons[r.e.Error()]++
			time.Sleep(time.Millisecond)
			continue
		}
		ok, all = append(ok, r.s), append(all, r.s)
	}
	line(end.String(), ok, bad, window)
	line("all", all, failed, time.Since(start))
	for reason, n := range reasons {
		fmt.Printf("failed %d times: %s\n", n, reason)
	}
	return failed
}

func percentile(samples []sample, p float64, of func(sample) time.Duration) float64 {
	values := make([]float64, len(samples))
	for i, s := range samples {
		values[i] = float64(of(s).Microseconds()) / 1000
	}
	slices.Sort(values)
	return values[int(p*float64(len(values)-1))]
}

func main() {
	addr := flag.String("serve", "", "run the fake model server on this address")
	slots := flag.Int("slots", 1024, "with -serve: answers the fake server writes at a time")
	users := flag.Int("users", 64, "requests in flight")
	rounds := flag.Int("rounds", 20, "requests per user and URL")
	long := flag.Duration("for", 0, "keep asking the first URL for this long")
	window := flag.Duration("window", 10*time.Second, "with -for: how often to report")
	vllm := flag.Bool("vllm", false, "the servers are real vLLM servers: make every answer the same length")
	policy := flag.Bool("policy", false, "let all requests share a long system prompt")
	model := flag.String("model", "fake", "model name to ask for")
	flag.Parse()
	if *addr != "" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := serve(*addr, *slots, ctx); err != nil {
			log.Fatal(err)
		}
		return
	}
	// About 6 KB, the size of a support conversation with its tool results. A real server would remember
	// a text it has just read, so each request differs from its first words on, unless -policy is set.
	// Then all share a long beginning, as conversations under one policy do.
	request := func() []byte {
		shared, own := "", fmt.Sprintf("Request %d. ", rand.Uint64())+strings.Repeat("Where is my order? ", 320)
		if *policy {
			shared, own = strings.Repeat("Refunds need a receipt and take five days. ", 110), fmt.Sprintf("Request %d. ", rand.Uint64())+strings.Repeat("Where is my order? ", 75)
		}
		// ignore_eos is vLLM's: without it a model stops when it has said enough, and runs cannot be compared.
		return fmt.Appendf(nil, `{"model":%q,"stream":true,"stream_options":{"include_usage":true},"max_tokens":%d%s,"messages":[{"role":"system","content":%q},{"role":"user","content":%q}]}`,
			*model, tokens, map[bool]string{true: `,"ignore_eos":true,"chat_template_kwargs":{"enable_thinking":false}`}[*vllm], "You are a support agent. "+shared, own)
	}
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: *users}}
	if *long > 0 {
		_, url, _ := strings.Cut(flag.Arg(0), "=")
		if soak(client, url, os.Getenv("BENCH_KEY"), request, *users, *long, *window) > 0 {
			os.Exit(1)
		}
		return
	}
	results, failures := map[string][]sample{}, map[string]int{}
	var mu sync.Mutex
	for round := range *rounds + 1 {
		for _, i := range rand.Perm(flag.NArg()) {
			name, url, _ := strings.Cut(flag.Arg(i), "=")
			var wg sync.WaitGroup
			for range *users {
				wg.Go(func() {
					s, err := ask(client, url, os.Getenv("BENCH_KEY"), request)
					mu.Lock()
					defer mu.Unlock()
					if round == 0 {
						return // connections are opened in this round
					}
					if err != nil {
						failures[name]++
						return
					}
					results[name] = append(results[name], s)
				})
			}
			wg.Wait()
		}
	}
	first := func(s sample) time.Duration { return s.first }
	total := func(s sample) time.Duration { return s.total }
	fmt.Printf("%d users, milliseconds\n%-10s %6s %6s %10s %10s %10s %10s\n", *users, "", "ok", "failed", "first p50", "first p95", "total p50", "total p95")
	for _, arg := range flag.Args() {
		name, _, _ := strings.Cut(arg, "=")
		r := results[name]
		if len(r) == 0 {
			fmt.Printf("%-10s %6d %6d\n", name, 0, failures[name])
			continue
		}
		fmt.Printf("%-10s %6d %6d %10.1f %10.1f %10.1f %10.1f\n", name, len(r), failures[name],
			percentile(r, .5, first), percentile(r, .95, first), percentile(r, .5, total), percentile(r, .95, total))
	}
}
