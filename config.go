package main

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const defaultInterval = 5 * time.Minute
const defaultConcurrency = 8

type pollConfig struct {
	interval    time.Duration
	concurrency int
	showLabels  bool
	providers   map[string]bool
}

func parseConfig(request []byte) (pollConfig, error) {
	var lifecycle struct {
		ConfigYAML []byte `json:"config_yaml"`
	}
	if len(request) > 0 && json.Unmarshal(request, &lifecycle) != nil {
		return pollConfig{}, errors.New("Invalid lifecycle request")
	}

	fields := struct {
		Interval    string   `yaml:"poll-interval"`
		Concurrency int      `yaml:"poll-concurrency"`
		ShowLabels  bool     `yaml:"show-labels"`
		Providers   []string `yaml:"providers"`
	}{Interval: defaultInterval.String(), Concurrency: defaultConcurrency}
	if err := yaml.Unmarshal(lifecycle.ConfigYAML, &fields); err != nil {
		return pollConfig{}, errors.New("Invalid quota-status configuration")
	}
	interval, err := time.ParseDuration(strings.TrimSpace(fields.Interval))
	if err != nil {
		return pollConfig{}, errors.New("poll-interval must be a duration")
	}
	if fields.Concurrency < 1 {
		return pollConfig{}, errors.New("poll-concurrency must be positive")
	}

	cfg := pollConfig{
		interval:    max(interval, time.Minute),
		concurrency: fields.Concurrency,
		showLabels:  fields.ShowLabels,
		providers:   make(map[string]bool, len(fields.Providers)),
	}
	for _, provider := range fields.Providers {
		if strings.TrimSpace(provider) != "" {
			cfg.providers[providerID(provider)] = true
		}
	}
	return cfg, nil
}

type configField struct {
	Name        string
	Type        string
	Default     any
	Description string
}

func pluginRegistration() any {
	return struct {
		SchemaVersion uint32          `json:"schema_version"`
		Metadata      any             `json:"metadata"`
		Capabilities  map[string]bool `json:"capabilities"`
	}{
		SchemaVersion: schemaVersion,
		Metadata: struct {
			Name             string
			Version          string
			Author           string
			GitHubRepository string
			ConfigFields     []configField
		}{
			Name: pluginID, Version: "0.1.0", Author: "KNN-07",
			GitHubRepository: "https://github.com/KNN-07/cliproxy-quota-status",
			ConfigFields: []configField{
				{"poll-interval", "string", "5m", "How often to poll quotas. Minimum 1m."},
				{"poll-concurrency", "integer", defaultConcurrency, "Maximum credentials polled concurrently."},
				{"show-labels", "boolean", false, "Display credential labels with email domains removed."},
				{"providers", "array", []string{}, "Only include these providers. Leave empty to include all providers."},
			},
		},
		Capabilities: map[string]bool{"management_api": true},
	}
}
