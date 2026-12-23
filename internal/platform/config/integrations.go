package config

import (
	"fmt"
	"time"
)

// IntegrationSettings controls the shared dispatcher and probe capacity,
// attempt policy and retention for an installation.
type IntegrationSettings struct {
	Workers            int
	PerSite            int
	PerIntegration     int
	Batch              int
	MaxAttempts        int
	RetryBase          time.Duration
	RetryMax           time.Duration
	AttemptTimeout     time.Duration
	PollInterval       time.Duration
	RetentionDelivered time.Duration
	RetentionFailed    time.Duration
}

func DefaultIntegrationSettings() IntegrationSettings {
	return IntegrationSettings{
		Workers: 4, PerSite: 2, PerIntegration: 1, Batch: 100,
		MaxAttempts: 8, RetryBase: 10 * time.Second, RetryMax: 10 * time.Minute,
		AttemptTimeout: 15 * time.Second, PollInterval: time.Second,
		RetentionDelivered: 30 * 24 * time.Hour, RetentionFailed: 90 * 24 * time.Hour,
	}
}

func (c IntegrationSettings) validate() error {
	for _, limit := range []struct {
		name       string
		value, max int
	}{
		{"workers", c.Workers, 256},
		{"per_site", c.PerSite, 256},
		{"per_integration", c.PerIntegration, 256},
		{"batch", c.Batch, 10000},
		{"max_attempts", c.MaxAttempts, 100},
	} {
		if limit.value < 1 || limit.value > limit.max {
			return fmt.Errorf("config: integration_%s must be between 1 and %d", limit.name, limit.max)
		}
	}
	for _, limit := range []struct {
		name       string
		value, max time.Duration
	}{
		{"retry_base", c.RetryBase, 24 * time.Hour},
		{"retry_max", c.RetryMax, 24 * time.Hour},
		{"attempt_timeout", c.AttemptTimeout, 5 * time.Minute},
		{"poll_interval", c.PollInterval, time.Hour},
		{"retention_delivered", c.RetentionDelivered, 3650 * 24 * time.Hour},
		{"retention_failed", c.RetentionFailed, 3650 * 24 * time.Hour},
	} {
		if limit.value < time.Millisecond || limit.value > limit.max {
			return fmt.Errorf("config: integration_%s must be between 1ms and %s", limit.name, limit.max)
		}
	}
	if c.RetryBase > c.RetryMax {
		return fmt.Errorf("config: integration_retry_base must not exceed integration_retry_max")
	}
	return nil
}
