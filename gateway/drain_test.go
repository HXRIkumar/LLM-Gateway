package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"
)

func TestStoppingFailsNoRequest(t *testing.T) {
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(time.Millisecond)
		_, _ = io.WriteString(w, "ok")
	})}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	flushed := false
	drained := drainOn(ctx, server, 300*time.Millisecond, func(context.Context) { flushed = true })
	go func() { _ = server.Serve(l) }()

	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 32}}
	time.AfterFunc(100*time.Millisecond, stop)
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() { // a client that goes elsewhere when it is asked to
			for n := 0; ; n++ {
				resp, err := client.Get("http://" + l.Addr().String())
				if err != nil {
					t.Errorf("request %d failed: %v", n, err)
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.Close {
					return
				}
			}
		})
	}
	wg.Wait()
	<-drained
	if !flushed {
		t.Error("the last step did not run")
	}
}
