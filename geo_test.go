package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func decodeGeoHeader(t *testing.T, header http.Header) map[string]any {
	t.Helper()
	payload, ok := strings.CutPrefix(header.Get("routing"), "happ://routing/onadd/")
	if !ok || header.Get("routing-geo-update-interval") != "24" {
		t.Fatal("нет профиля геобаз или суточного интервала")
	}
	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		t.Fatal(err)
	}
	var profile map[string]any
	if err := json.Unmarshal(raw, &profile); err != nil {
		t.Fatal(err)
	}
	return profile
}

func wantSelectiveSites() []any {
	return []any{
		"geosite:ru-blocked", "geosite:youtube", "geosite:telegram", "geosite:discord",
		"geosite:category-ai-!cn", "geosite:meta", "geosite:twitter", "geosite:linkedin", "geosite:signal",
		"geosite:notion", "geosite:spotify", "geosite:netflix", "geosite:reddit", "geosite:tiktok",
		"geosite:category-porn",
	}
}

func TestGeoHeaders(t *testing.T) {
	dir := t.TempDir()
	const routing = `{"Geoipurl":"https://files.example/ip.dat","Geositeurl":"https://files.example/site.dat","DirectSites":["geosite:unused"]}`
	if err := os.WriteFile(filepath.Join(dir, "routing.json"), []byte(routing), 0600); err != nil {
		t.Fatal(err)
	}
	first := newSource(t, http.StatusOK, simpleServer)
	second := newSource(t, http.StatusOK, balancedServer)
	c, err := loadConfig(func(k string) string {
		return map[string]string{
			"EXTERNAL_SUBSCRIPTIONS_JSON": "1",
			"EXTERNAL_SUBSCRIPTIONS":      "selective|" + first.URL + "/secret full|" + second.URL + "/other",
			"ROUTING_DIR":                 dir,
		}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	f, advance := clockedFetcher(testLog)
	h := newHandler(c, f, testLog)
	rec := get(t, h, "/sub/id")
	p := decodeGeoHeader(t, rec.Header())
	want := map[string]any{
		"Name": "NormanProject", "UseChunkFiles": "true",
		"Geoipurl": "https://files.example/ip.dat", "Geositeurl": "https://files.example/site.dat",
		"DirectIp":    []any{"geoip:private", "geoip:ru-whitelist"},
		"DirectSites": []any{"geosite:ozon", "geosite:wildberries", "geosite:yandex", "geosite:vk", "geosite:avito", "geosite:2gis"},
		"ProxyIp":     []any{"geoip:ru-blocked", "geoip:telegram"},
		"ProxySites":  wantSelectiveSites(),
		"LastUpdated": strconv.FormatInt(f.now().UTC().Truncate(24*time.Hour).Unix(), 10),
	}
	if !reflect.DeepEqual(p, want) {
		t.Fatalf("профиль геобаз: %v, ожидался %v", p, want)
	}
	advance(12*time.Hour - time.Second)
	if get(t, h, "/sub/id").Header().Get("routing") != rec.Header().Get("routing") {
		t.Fatal("профиль изменился до полуночи UTC")
	}
	advance(time.Second)
	next := get(t, h, "/sub/id")
	want["LastUpdated"] = strconv.FormatInt(f.now().Unix(), 10)
	if !reflect.DeepEqual(decodeGeoHeader(t, next.Header()), want) || next.Body.String() != rec.Body.String() {
		t.Fatal("за сутки должна измениться только метка профиля")
	}
}

func TestGeoHeadersScope(t *testing.T) {
	src := newSource(t, 200, simpleServer)
	down := newSource(t, 502, "")
	full := routedConfig(t, "full|"+src.URL)
	full.AllowedIDs = []string{"good"}
	h := newHandler(full, newFetcher(testLog), testLog)
	p := decodeGeoHeader(t, get(t, h, "/sub/good").Header())
	if !reflect.DeepEqual(p["DirectSites"], []any{"geosite:ozon", "geosite:wildberries", "geosite:yandex", "geosite:vk", "geosite:avito", "geosite:2gis"}) {
		t.Errorf("неверные категории прямого доступа в full: %v", p["DirectSites"])
	}
	if !reflect.DeepEqual(p["DirectIp"], []any{"geoip:private", "geoip:ru-whitelist"}) || len(p["ProxySites"].([]any)) != 0 || len(p["ProxyIp"].([]any)) != 0 {
		t.Fatalf("в full попали категории другого профиля: %v", p)
	}
	for name, tc := range map[string]struct {
		c    config
		path string
		code int
	}{
		"JSON без профиля":       {routedConfig(t, src.URL), "/sub/id", 200},
		"обычная подписка":       {config{Sub: "sub", External: []string{src.URL}, Routing: true, SiteHost: "example.com"}, "/sub/id", 200},
		"неверный идентификатор": {full, "/sub/unknown", 404},
		"ошибка источника":       {routedConfig(t, "full|"+down.URL), "/sub/id", 502},
		"проверка доступности":   {full, "/healthz", 200},
	} {
		t.Run(name, func(t *testing.T) {
			rec := get(t, newHandler(tc.c, newFetcher(testLog), testLog), tc.path)
			if rec.Code != tc.code || rec.Header().Get("routing") != "" || rec.Header().Get("routing-geo-update-interval") != "" {
				t.Fatalf("код %d, заголовки %v", rec.Code, rec.Header())
			}
		})
	}
}

func TestInvalidGeoURLs(t *testing.T) {
	for name, raw := range map[string]string{
		"нет файла":      "",
		"не JSON":        "{",
		"нет GeoSite":    `{"Geoipurl":"https://example.com/geoip.dat"}`,
		"неверная схема": `{"Geoipurl":"file:///secret","Geositeurl":"https://example.com/geosite.dat"}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if raw != "" {
				if err := os.WriteFile(filepath.Join(dir, "routing.json"), []byte(raw), 0600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := loadConfig(func(k string) string {
				return map[string]string{
					"EXTERNAL_SUBSCRIPTIONS_JSON": "1", "EXTERNAL_SUBSCRIPTIONS": "full|https://example.com/secret", "ROUTING_DIR": dir,
				}[k]
			})
			if err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatalf("ошибка: %v", err)
			}
		})
	}
}
