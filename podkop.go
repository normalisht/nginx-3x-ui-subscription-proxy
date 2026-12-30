package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

type podkopLists struct {
	client  *http.Client
	cache   string
	current atomic.Pointer[podkopSnapshot]
}

type podkopSnapshot struct {
	Sources              geoURLs
	DomainRules, IPRules []string
	Domains, Subnets     json.RawMessage
}

func (l *podkopLists) start(ctx context.Context, p routingProfile, urls geoURLs, log *slog.Logger) {
	l.cache = ".cache/podkop.json"
	l.client = rulesClient(3 * time.Minute)
	var old podkopSnapshot
	if raw, err := os.ReadFile(l.cache); err == nil && json.Unmarshal(raw, &old) == nil && old.Sources == urls &&
		slices.Equal(old.DomainRules, p.ProxyDomains) && slices.Equal(old.IPRules, p.ProxyIPs) && len(old.Domains) > 0 && len(old.Subnets) > 0 {
		l.current.Store(&old)
	}
	go func() {
		for ctx.Err() == nil {
			delay := 6 * time.Hour
			if !l.refresh(ctx, p, urls, log) {
				delay = 15 * time.Minute
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
		}
	}()
}

func (l *podkopLists) build(ctx context.Context, address string, rules []string, ip bool) (json.RawMessage, error) {
	var data io.Reader
	if slices.ContainsFunc(rules, func(s string) bool { return strings.HasPrefix(s, "geoip:") || strings.HasPrefix(s, "geosite:") }) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil || req.URL.Scheme != "https" {
			return nil, errors.New("для геобазы требуется HTTPS")
		}
		resp, err := l.client.Do(req)
		if err != nil {
			return nil, errors.New("не удалось загрузить геобазу")
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return nil, errors.New("ошибка ответа сервера геобазы")
		}
		data = resp.Body
	}
	r, err := parseGeodata(data, rules, ip)
	if err != nil {
		return nil, err
	}
	if len(r.Domain)+len(r.Suffix)+len(r.Keyword)+len(r.Regex)+len(r.CIDR) == 0 {
		return nil, errors.New("пустой список Podkop")
	}
	return json.Marshal(map[string]any{"version": 3, "rules": []podkopRule{r}})
}

func (l *podkopLists) refresh(ctx context.Context, p routingProfile, urls geoURLs, log *slog.Logger) bool {
	next := podkopSnapshot{Sources: urls, DomainRules: p.ProxyDomains, IPRules: p.ProxyIPs}
	var err error
	next.Domains, err = l.build(ctx, urls.GeoSite, p.ProxyDomains, false)
	if err == nil {
		next.Subnets, err = l.build(ctx, urls.GeoIP, p.ProxyIPs, true)
	}
	if err != nil {
		log.Warn("не удалось обновить списки Podkop", "err", err)
		return false
	}
	raw, err := json.Marshal(next)
	if err == nil {
		err = saveRules(l.cache, raw)
	}
	if err != nil {
		log.Warn("списки Podkop обновлены только в памяти", "err", err)
	}
	l.current.Store(&next)
	log.Info("обновлены списки Podkop", "domains_bytes", len(next.Domains), "subnets_bytes", len(next.Subnets))
	return true
}

func (l *podkopLists) serve(w http.ResponseWriter, r *http.Request) {
	snapshot := l.current.Load()
	if snapshot == nil {
		http.Error(w, "Rules not ready", http.StatusServiceUnavailable)
		return
	}
	body := snapshot.Domains
	if r.URL.Path == "/routing/podkop/subnets.json" {
		body = snapshot.Subnets
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}
