package config

import (
	"encoding/json"
	"os"

	"tlsrequester/pkg/requester"
)

func Load(path string) (requester.ServerConfig, error) {
	cfg := requester.DefaultServerConfig()
	if path == "" {
		cfg.ApplyDefaults()
		return cfg, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, err
	}
	cfg.ApplyDefaults()
	return cfg, nil
}
