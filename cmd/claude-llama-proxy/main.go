package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"claude-llama-proxy/internal/proxy"
)

func main() {
	cfgPath := flag.String("config", "config.json", "caminho do arquivo config.json")
	flag.Parse()

	cfg, err := proxy.LoadConfig(*cfgPath)
	if err != nil {
		log.Fatalf("falha ao carregar config: %v", err)
	}

	rt, err := proxy.NewRouter(cfg)
	if err != nil {
		log.Fatalf("falha ao inicializar roteador: %v", err)
	}

	log.Printf("claude-llama-proxy ouvindo em %s (default -> %s)", cfg.Listen, cfg.Default)
	for model, rc := range cfg.Routes {
		authInfo := ""
		if rc.APIKey != "" {
			authInfo = " (api_key configurada)"
		}
		log.Printf("  rota: %s -> %s%s", model, rc.URL, authInfo)
	}
	if cfg.Auto != nil {
		alias := cfg.Auto.Alias
		if alias == "" {
			alias = "auto"
		}
		if cfg.Auto.Medium != "" {
			log.Printf("  auto: %s -> small=%s | medium=%s | large=%s", alias, cfg.Auto.Small, cfg.Auto.Medium, cfg.Auto.Large)
		} else {
			log.Printf("  auto: %s -> small=%s | large=%s", alias, cfg.Auto.Small, cfg.Auto.Large)
		}
	}

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           rt,
		ReadHeaderTimeout: 10 * time.Second,
	}
	if err := srv.ListenAndServe(); err != nil {
		log.Fatalf("servidor encerrou com erro: %v", err)
	}
}
