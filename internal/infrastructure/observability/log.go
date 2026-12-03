// Package observability wires logs, Prometheus metrics and the probe endpoints
// of the binaries. It lives in the infrastructure layer: the domain and the use
// cases only see the small ports in package application.
package observability

import (
	"log/slog"
	"os"
)

// SetupLogger makes JSON logs on stdout the default logger, tagged with the
// service name. The level comes from LOG_LEVEL (debug, info, warn or error;
// info when empty or invalid).
func SetupLogger(service string) *slog.Logger {
	var level slog.Level
	levelErr := level.UnmarshalText([]byte(os.Getenv("LOG_LEVEL")))
	if os.Getenv("LOG_LEVEL") == "" {
		level, levelErr = slog.LevelInfo, nil
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level})).With("service", service)
	slog.SetDefault(log)
	if levelErr != nil {
		log.Warn("invalid LOG_LEVEL, using info", "value", os.Getenv("LOG_LEVEL"))
	}
	return log
}
