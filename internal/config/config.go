package config

import (
	"os"

	"github.com/joho/godotenv"
)

type Config struct {
	PostgresURL string
}

func LoadConfig() *Config {
	_ = godotenv.Load()
	cfg := &Config{
		PostgresURL: getEnv("",""),
	}
	return cfg
}

func getEnv(name, fallback string) string {
	value := os.Getenv(name)
	if value == "" {
		return fallback
	}
	return value
}