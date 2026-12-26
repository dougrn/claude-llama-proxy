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

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           rt,
		ReadHeaderTimeout: 10 * time.Second,
	}
	if err := srv.ListenAndServe(); err != nil {
		log.Fatalf("servidor encerrou com erro: %v", err)
	}
}
