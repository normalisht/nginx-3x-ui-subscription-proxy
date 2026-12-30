// subproxy объединяет подписки нескольких серверов 3x-UI и сторонних VPN-сервисов в одну ссылку.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/crypto/acme/autocert"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	var err error
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		err = healthcheck()
	} else {
		var c config
		if c, err = loadConfig(os.Getenv); err == nil {
			err = run(c, log)
		}
	}
	if err != nil {
		log.Error("остановлен с ошибкой", "err", err)
		os.Exit(1)
	}
}

func run(c config, log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	f := newFetcher(log)
	for _, p := range c.Profiles {
		if p.full && p.FarestzEnabled {
			f.farestz.start(ctx, p, log)
			break
		}
	}
	for _, p := range c.Profiles {
		if !p.full {
			f.podkop.start(ctx, p, c.GeoProfile.geoURLs, log)
			break
		}
	}
	h := newHandler(c, f, log)
	var servers []*http.Server
	if c.TLS {
		m := &autocert.Manager{
			Prompt:     autocert.AcceptTOS,
			HostPolicy: autocert.HostWhitelist(c.SiteHost),
			Cache:      autocert.DirCache(c.CertDir),
			Email:      c.Email,
		}
		// На 80 — проверка Let's Encrypt (http-01), /healthz и редирект на HTTPS.
		plain := http.NewServeMux()
		plain.HandleFunc("GET /healthz", healthz)
		plain.Handle("/", m.HTTPHandler(nil))
		servers = append(servers,
			&http.Server{Addr: c.HTTPAddr, Handler: plain, ReadHeaderTimeout: 10 * time.Second},
			&http.Server{Addr: c.HTTPSAddr, Handler: h, TLSConfig: m.TLSConfig(), ReadHeaderTimeout: 10 * time.Second},
		)
	} else {
		servers = append(servers, &http.Server{Addr: c.HTTPAddr, Handler: h, ReadHeaderTimeout: 10 * time.Second})
	}

	errc := make(chan error, len(servers))
	for _, srv := range servers {
		go func() {
			log.Info("HTTP запущен", "addr", srv.Addr, "tls", srv.TLSConfig != nil)
			var err error
			if srv.TLSConfig != nil {
				err = srv.ListenAndServeTLS("", "")
			} else {
				err = srv.ListenAndServe()
			}
			if !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}()
	}

	var err error
	select {
	case <-ctx.Done():
	case err = <-errc:
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, srv := range servers {
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Error("ошибка остановки сервера", "err", err)
		}
	}
	log.Info("остановлен")
	return err
}

func newHandler(c config, f *fetcher, log *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", healthz)
	for _, p := range c.Profiles {
		if !p.full {
			mux.HandleFunc("GET /routing/podkop/domains.json", f.podkop.serve)
			mux.HandleFunc("GET /routing/podkop/subnets.json", f.podkop.serve)
			break
		}
	}
	routing := http.StripPrefix("/routing/", http.FileServer(http.Dir(c.RoutingDir)))
	mux.HandleFunc("GET /routing/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/") { // без списка файлов каталога
			http.NotFound(w, r)
			return
		}
		routing.ServeHTTP(w, r)
	})
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		id, ok := subscriptionID(c.Sub, r.URL.Path)
		// В JSON-режиме id не уходит к источникам: без этой проверки подписку отдал бы любой адрес.
		if !ok || (len(c.AllowedIDs) > 0 && !slices.Contains(c.AllowedIDs, id)) {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("format") == "obhodiq" {
			if len(c.Profiles) == 0 {
				http.NotFound(w, r)
				return
			}
			body := f.obhodiq(r.Context(), c)
			if body == "" {
				http.Error(w, "No configs available", http.StatusBadGateway)
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write([]byte(body))
			return
		}
		body, ok := f.subscription(r.Context(), c, id)
		if !ok {
			log.Warn("подписка пуста: ни один источник не ответил")
			http.Error(w, "No configs available", http.StatusBadGateway)
			return
		}
		contentType := "text/plain; charset=utf-8"
		if c.JSON {
			contentType = "application/json; charset=utf-8"
			if len(c.Profiles) > 0 {
				routing, err := c.GeoProfile.header(f.now())
				if err != nil {
					log.Error("сборка профиля геобаз", "err", err)
					http.Error(w, "Internal Server Error", http.StatusInternalServerError)
					return
				}
				w.Header().Set("routing", routing)
				w.Header().Set("routing-geo-update-interval", "24")
			}
		}
		w.Header().Set("Content-Type", contentType)
		// Ошибку записи в ResponseWriter обработать некуда: клиент уже получил заголовки.
		_, _ = w.Write([]byte(body))
	})
	return mux
}

// idRe — id подписки 3x-UI. Иное в адрес сервера не подставляем: «?», «#» или «..» в id
// поменяли бы запрос к 3x-UI.
var idRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// subscriptionID достаёт id из пути /<sub>/<id> (допустим «/» на конце).
func subscriptionID(sub, path string) (string, bool) {
	id, ok := strings.CutPrefix(path, "/"+sub+"/")
	id = strings.TrimSuffix(id, "/")
	if !ok || !idRe.MatchString(id) {
		return "", false
	}
	return id, true
}

func healthz(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) }

// healthcheck — для Docker: в distroless нет ни curl, ни wget.
func healthcheck() error {
	_, port, err := net.SplitHostPort(or(os.Getenv("HTTP_ADDR"), ":8080"))
	if err != nil {
		return err
	}
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Get("http://127.0.0.1:" + port + "/healthz")
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthz: %s", resp.Status)
	}
	return nil
}
