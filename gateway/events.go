package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/twmb/franz-go/pkg/kgo"
)

const eventTopic = "gateway.requests"

var eventsLost = promauto.NewCounter(prometheus.CounterOpts{
	Name: "conduit_events_lost_total", Help: "Finished requests that could not be published to Kafka. They are still in the log.",
})

// Event is what billing needs to know about a finished request. It holds no prompt and no answer.
type Event struct {
	ID           string    `json:"id"`
	At           time.Time `json:"at"`
	Trace        string    `json:"trace"`
	Tenant       string    `json:"tenant"`
	Model        string    `json:"model"`
	Upstream     string    `json:"upstream"`
	Status       int       `json:"status"`
	InputTokens  int       `json:"input_tokens"`
	CachedTokens int       `json:"cached_tokens"`
	OutputTokens int       `json:"output_tokens"`
	USD          string    `json:"usd"` // exactly what the budget was charged, as a decimal
	Escalated    string    `json:"escalated"`
	MS           int64     `json:"ms"`
}

func decimal(nanos int64) string { return fmt.Sprintf("%d.%09d", nanos/1e9, nanos%1e9) }

// Events publishes finished requests to Kafka. A nil *Events does nothing.
//
// Publishing never holds a request up: records wait in memory and are sent in the background, retried
// until Kafka confirms them. Records still in memory when a gateway is killed without warning are
// lost to Kafka, but not to the log.
type Events struct{ client *kgo.Client }

func openEvents(brokers string) (*Events, error) {
	if brokers == "" {
		return nil, nil
	}
	client, err := kgo.NewClient(
		kgo.SeedBrokers(strings.Split(brokers, ",")...),
		kgo.DefaultProduceTopic(eventTopic),
		kgo.AllowAutoTopicCreation(),
		kgo.ProducerLinger(20*time.Millisecond),
		kgo.MaxBufferedRecords(100_000),
	)
	if err != nil {
		return nil, err
	}
	return &Events{client}, nil
}

func (e *Events) Publish(event Event) {
	if e == nil {
		return
	}
	event.ID = rand.Text()
	value, _ := json.Marshal(event)
	e.client.TryProduce(context.Background(), &kgo.Record{Key: []byte(event.ID), Value: value}, func(_ *kgo.Record, err error) {
		if err != nil {
			eventsLost.Inc()
			slog.Error("event not published", "event", event, "error", err)
		}
	})
}

// Close sends what is still waiting.
func (e *Events) Close(ctx context.Context) {
	if e == nil {
		return
	}
	if err := e.client.Flush(ctx); err != nil {
		slog.Error("events left unpublished", "count", e.client.BufferedProduceRecords(), "error", err)
	}
	e.client.Close()
}
