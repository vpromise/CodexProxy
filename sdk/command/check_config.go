package command

import (
	"crypto/tls"
	"encoding/json"
	"flag"
	"io"
	"net"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/watcher/synthesizer"
	log "github.com/sirupsen/logrus"
)

func wantsConfigCheck(args []string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "-check-config" || a == "--check-config" || strings.HasPrefix(a, "-check-config=") || strings.HasPrefix(a, "--check-config=") {
			return true
		}
	}
	return false
}

type configCheckReport struct {
	Valid    bool     `json:"valid"`
	Errors   []string `json:"errors"`
	Warnings []string `json:"warnings"`
	Port     int      `json:"port"`
	TLS      bool     `json:"tls_enabled"`
	Strategy string   `json:"strategy,omitempty"`
	Routes   int      `json:"configured_routes"`
}

// Keep all diagnostics independent of credentials, paths and untrusted YAML values.
func runConfigCheck(args []string, defaultPath string, out io.Writer) int {
	flags := flag.NewFlagSet("check-config", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	path := flags.String("config", defaultPluginBootstrapConfigPath(defaultPath), "")
	check := flags.Bool("check-config", false, "")
	report := configCheckReport{Errors: []string{}, Warnings: []string{}}
	if err := flags.Parse(args); err != nil || !*check || flags.NArg() != 0 {
		report.Errors = append(report.Errors, "expected -check-config and optional -config path")
	} else {
		// This branch runs before any other command initialization or background workers.
		old := log.StandardLogger().Out
		log.SetOutput(io.Discard)
		defer log.SetOutput(old)
		cfg, err := config.LoadConfigReadOnly(*path)
		if err != nil {
			report.Errors = append(report.Errors, "cannot read, parse or validate configuration")
		} else {
			report.validate(cfg)
		}
	}
	report.Valid = len(report.Errors) == 0
	if err := json.NewEncoder(out).Encode(report); err != nil || !report.Valid {
		return 1
	}
	return 0
}

func (r *configCheckReport) validate(cfg *config.Config) {
	r.Port, r.TLS = cfg.Port, cfg.TLS.Enable
	if cfg.Port < 0 || cfg.Port > 65535 {
		r.Errors = append(r.Errors, "invalid listener port")
	} else if cfg.Port == 0 {
		r.Warnings = append(r.Warnings, "ephemeral listener port")
	}
	if h := cfg.Host; h != "" && net.ParseIP(h) == nil && (strings.ContainsAny(h, "/[]: \t\r\n") || len(h) > 253) {
		r.Errors = append(r.Errors, "invalid listener host")
	}
	if r.TLS {
		if _, err := tls.LoadX509KeyPair(cfg.TLS.Cert, cfg.TLS.Key); err != nil {
			r.Errors = append(r.Errors, "invalid TLS certificate or key")
		}
	}
	strategy, ok := config.NormalizeRoutingStrategy(cfg.Routing.Strategy)
	r.Strategy = strategy
	if !ok {
		r.Errors = append(r.Errors, "invalid routing strategy")
	}
	if raw := strings.TrimSpace(cfg.Routing.SessionAffinityTTL); raw != "" {
		if ttl, err := time.ParseDuration(raw); err != nil || ttl <= 0 {
			r.Errors = append(r.Errors, "invalid session affinity TTL")
		}
	}
	routes, err := synthesizer.NewConfigSynthesizer().Synthesize(&synthesizer.SynthesisContext{Config: cfg, IDGenerator: synthesizer.NewStableIDGenerator()})
	if err != nil {
		r.Errors = append(r.Errors, "cannot synthesize configured routes")
		return
	}
	r.Routes = len(routes)
	if len(routes) == 0 {
		r.Warnings = append(r.Warnings, "no configured API key routes, auth files were not inspected")
	}
}
