package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/net/publicsuffix"
)

const (
	farestzURL     = "https://github.com/farestz/whitelists/releases/latest/download/whitedomains.list"
	maxFarestzSize = 512 << 10
)

type farestzList struct {
	url, cache string
	client     *http.Client
	current    atomic.Pointer[routingProfile]
}

func (l *farestzList) start(ctx context.Context, manual routingProfile, log *slog.Logger) {
	l.url, l.cache = farestzURL, ".cache/farestz.list"
	l.client = rulesClient(30 * time.Second)
	l.restore(manual, log)
	go func() {
		for ctx.Err() == nil {
			delay := 6 * time.Hour
			if !l.refresh(ctx, manual, log) {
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

func (l *farestzList) restore(manual routingProfile, log *slog.Logger) {
	data, err := os.ReadFile(l.cache)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	// В кеше исходный список: при перезапуске применяются актуальные исключения.
	p, parseErr := manual.withFarestz(data)
	if err != nil || parseErr != nil {
		log.Warn("кеш farestz недоступен, используются ручные правила")
		return
	}
	l.current.Store(&p)
}

func (l *farestzList) refresh(ctx context.Context, manual routingProfile, log *slog.Logger) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.url, nil)
	if err != nil {
		return false
	}
	resp, err := l.client.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("список farestz недоступен", "host", hostOf(l.url))
		}
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		log.Warn("ошибка загрузки farestz", "host", hostOf(l.url), "status", resp.StatusCode)
		return false
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxFarestzSize+1))
	p, parseErr := manual.withFarestz(data)
	if err != nil || parseErr != nil {
		log.Warn("список farestz повреждён, правила оставлены без изменений")
		return false
	}
	if err := saveRules(l.cache, data); err != nil {
		log.Warn("список farestz обновлён только в памяти", "err", err)
	}
	l.current.Store(&p)
	log.Info("обновлён список farestz", "added", len(p.DirectDomains)-len(manual.DirectDomains))
	return true
}

func saveRules(cache string, data []byte) error {
	dir := filepath.Dir(cache)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, "rules-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	_, err = file.Write(data)
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), cache)
}

var domainLabel = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")

func validDomain(name string) bool {
	if len(name) > 253 || !strings.Contains(name, ".") {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if !domainLabel.MatchString(label) {
			return false
		}
	}
	_, known := publicsuffix.PublicSuffix(name[strings.LastIndexByte(name, '.')+1:])
	return known
}

func withinDomain(name, parent string) bool {
	return name == parent || strings.HasSuffix(name, "."+parent)
}

func (p routingProfile) withFarestz(data []byte) (routingProfile, error) {
	if len(data) > maxFarestzSize {
		return p, errors.New("превышен размер списка farestz")
	}
	domains := make(map[string]bool)
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		raw, ok := strings.CutPrefix(line, "DOMAIN-SUFFIX,")
		name := strings.ToLower(raw)
		if !ok || !validDomain(name) {
			return p, errors.New("неверное правило farestz")
		}
		if suffix, _ := publicsuffix.PublicSuffix(name); suffix == name {
			continue
		}
		domains[name] = true
	}
	if len(domains) == 0 {
		return p, errors.New("пустой список farestz")
	}
	for name := range domains {
		// Внешнее родительское правило тоже открыло бы исключённый поддомен.
		if slices.ContainsFunc(p.FarestzExclude, func(skip string) bool {
			return withinDomain(name, skip) || withinDomain(skip, name)
		}) {
			delete(domains, name)
		}
	}
	for _, rule := range p.DirectDomains {
		if name, ok := strings.CutPrefix(rule, "domain:"); ok {
			domains[name] = false
		}
	}
	p.DirectDomains = slices.Clone(p.DirectDomains)
	var extra []string
	for name, add := range domains {
		if !add {
			continue
		}
		parent := name
		for {
			_, rest, ok := strings.Cut(parent, ".")
			if !ok {
				extra = append(extra, "domain:"+name)
				break
			}
			if _, covered := domains[rest]; covered {
				break
			}
			parent = rest
		}
	}
	slices.Sort(extra)
	p.DirectDomains = append(p.DirectDomains, extra...)
	return p, nil
}

func rulesClient(timeout time.Duration) *http.Client {
	// Для внешних правил обязательна проверка TLS, заголовки подписок не передаются.
	return &http.Client{Timeout: timeout, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" || len(via) >= 10 {
			return http.ErrUseLastResponse
		}
		return nil
	}}
}
