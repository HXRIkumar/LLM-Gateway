package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is read once at start-up. API keys are named by environment variable and never appear in the file.
type Config struct {
	Listen    string              `yaml:"listen"`
	Upstreams map[string]Upstream `yaml:"upstreams"`
	Models    map[string]Model    `yaml:"models"`
	Tenants   []Tenant            `yaml:"tenants"`
	Breaker   BreakerConfig       `yaml:"breaker"`
	// DrainDelay is how long a gateway that has been told to stop goes on serving, while it asks clients
	// to connect elsewhere. In Kubernetes about 10 seconds, on a laptop 0.
	DrainDelay time.Duration `yaml:"drain_delay"`
	// RedisURL lets several gateways share budgets and rate limits. Without it they are kept in
	// memory, which is right for a single gateway only.
	RedisURL string `yaml:"redis_url"`
	// KafkaBrokers, separated by commas, receive one event for each finished request.
	KafkaBrokers string `yaml:"kafka_brokers"`
}

type Upstream struct {
	BaseURL   string `yaml:"base_url"`
	APIKeyEnv string `yaml:"api_key_env"`
	// API is "chat" (the default) or "responses".
	API string `yaml:"api"`
	// HeaderTimeout bounds the wait for the first byte. A long answer that is streaming is never cut off.
	HeaderTimeout time.Duration `yaml:"header_timeout"`
	// Balance looks up every address behind the name in BaseURL and sends each request to the least
	// busy one. For a headless Kubernetes service in front of model servers.
	Balance bool `yaml:"balance"`
}

// Model is a name clients ask for, and the targets that can serve it, in order of preference.
type Model struct {
	Targets []Target `yaml:"targets"`
}

type Target struct {
	Upstream string `yaml:"upstream"`
	Model    string `yaml:"model"`
	// USD per million tokens. A model we serve ourselves has no token price.
	InputPrice  float64 `yaml:"input_price"`
	CachedPrice float64 `yaml:"cached_price"`
	OutputPrice float64 `yaml:"output_price"`
	// Check holds this target's answer until code has verified it, and moves on to the next target if
	// it is broken. It is meant for a small model in front of a large one.
	Check bool `yaml:"check"`
	// Params are added to each request for this target, or replace what the client sent. Targets
	// differ: one takes a reasoning effort, another a chat template setting. null removes a field.
	Params map[string]any `yaml:"params"`
}

type Tenant struct {
	Name              string  `yaml:"name"`
	KeySHA256         string  `yaml:"key_sha256"`
	RequestsPerMinute float64 `yaml:"requests_per_minute"`
	// BudgetUSD of 0 means no limit. With a budget, a request that sets no longest answer gets 4,096 tokens.
	BudgetUSD float64 `yaml:"budget_usd"`
}

type BreakerConfig struct {
	Failures int           `yaml:"failures"`
	Cooldown time.Duration `yaml:"cooldown"`
}

func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c := &Config{Listen: ":8080", Breaker: BreakerConfig{Failures: 5, Cooldown: 30 * time.Second}}
	if err := yaml.Unmarshal(raw, c); err != nil {
		return nil, err
	}
	return c, c.validate()
}

func (c *Config) validate() error {
	var errs []error
	for name, m := range c.Models {
		if len(m.Targets) == 0 {
			errs = append(errs, fmt.Errorf("model %q has no targets", name))
		}
		for _, t := range m.Targets {
			if _, ok := c.Upstreams[t.Upstream]; !ok {
				errs = append(errs, fmt.Errorf("model %q uses unknown upstream %q", name, t.Upstream))
			}
		}
	}
	for name, u := range c.Upstreams {
		if _, err := url.Parse(u.BaseURL); err != nil || u.BaseURL == "" {
			errs = append(errs, fmt.Errorf("upstream %q needs a valid base_url", name))
		}
		if u.API != "" && u.API != apiChat && u.API != apiResponses {
			errs = append(errs, fmt.Errorf("upstream %q has an unknown api %q", name, u.API))
		}
	}
	for _, t := range c.Tenants {
		if len(t.KeySHA256) != 64 {
			errs = append(errs, fmt.Errorf("tenant %q needs the SHA-256 of its key in hex", t.Name))
		}
	}
	return errors.Join(errs...)
}
