package main

import (
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const simpleServer = `{
 "remarks":"Германия",
 "outbounds":[{"protocol":"vless","tag":"vpn"},{"protocol":"freedom","tag":"bypass"},{"protocol":"dns","tag":"resolver"}],
 "dns":{"tag":"queries","servers":["localhost"],"queryStrategy":"UseIPv4"},
 "routing":{"domainStrategy":"IPIfNonMatch","rules":[
   {"inboundTag":["queries"],"outboundTag":"vpn"},
   {"network":"tcp,udp","port":"53","outboundTag":"resolver"},
   {"domain":["domain:old.example"],"outboundTag":"bypass"}
 ]}}`

const balancedServer = `{
 "remarks":"Германия",
 "outbounds":[{"protocol":"vless","tag":"a"},{"protocol":"vless","tag":"b"},
   {"protocol":"freedom","tag":"local"},{"protocol":"loopback","tag":"retry","settings":{"inboundTag":"second"}}],
 "burstObservatory":{"subjectSelector":["a","b"]},
 "routing":{"balancers":[{"tag":"backup","selector":["b"]},{"tag":"main","selector":["a"],"fallbackTag":"retry"}],
 "rules":[{"inboundTag":["second"],"balancerTag":"backup"},
   {"domain":["domain:old.example"],"outboundTag":"local"},
   {"network":"tcp,udp","balancerTag":"main"}]}}`

func routedConfig(t *testing.T, sources string) config {
	t.Helper()
	c, err := loadConfig(func(k string) string {
		return map[string]string{
			"EXTERNAL_SUBSCRIPTIONS_JSON": "1", "EXTERNAL_SUBSCRIPTIONS": sources,
		}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSourceRouting(t *testing.T) {
	a := newSource(t, 200, b64("["+simpleServer+","+balancedServer+"]"))
	b := newSource(t, 200, "["+simpleServer+","+balancedServer+"]")
	c := routedConfig(t, "selective|"+a.URL+"/one full|"+b.URL+"/two")
	f, advance := clockedFetcher(testLog)
	h := newHandler(c, f, testLog)
	rec := get(t, h, "/sub/id")
	if rec.Code != 200 || a.path != "/one" || b.path != "/two" {
		t.Fatalf("ответ %d, пути %q %q", rec.Code, a.path, b.path)
	}
	var servers []struct {
		Remarks string
		Routing struct {
			DomainStrategy string
			Rules          []map[string]any
			Balancers      []any
		}
		DNS struct {
			Tag, QueryStrategy string
			Servers            []string
		}
		BurstObservatory any
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &servers); err != nil || len(servers) != 6 {
		t.Fatalf("серверов %d, ошибка %v", len(servers), err)
	}
	if strings.Contains(rec.Body.String(), "old.example") {
		t.Fatal("остались правила провайдера")
	}
	for i, s := range servers {
		rules := s.Routing.Rules
		key, proxy, direct := "outboundTag", "vpn", "bypass"
		if i%2 == 1 {
			key, proxy, direct = "balancerTag", "main", "local"
			if len(s.Routing.Balancers) != 2 || s.BurstObservatory == nil || rules[0]["balancerTag"] != "backup" {
				t.Fatalf("нарушена цепочка балансировщиков: %v", s)
			}
		} else if s.DNS.Tag != "queries" || s.DNS.QueryStrategy != "UseIPv4" || rules[1]["outboundTag"] != "resolver" {
			t.Fatalf("потеряны настройки DNS: %v", s)
		}
		if len(s.DNS.Servers) == 0 || s.DNS.Servers[0] == "localhost" || s.DNS.Tag == "" {
			t.Fatalf("DNS: %v", s.DNS)
		}
		dns := rules[i%2]
		if !reflect.DeepEqual(dns["inboundTag"], []any{s.DNS.Tag}) || dns[key] != proxy {
			t.Errorf("DNS вне VPN: %v", dns)
		}
		last := rules[len(rules)-1]
		raw, _ := json.Marshal(rules)
		if s.Routing.DomainStrategy != "IPOnDemand" || last["network"] != "tcp,udp" || !strings.Contains(string(raw), "geoip:private") {
			t.Errorf("стратегия %q, правила %s", s.Routing.DomainStrategy, raw)
		}
		if i >= 4 {
			want := []string{"Германия", "Германия (2)"}[i-4]
			if s.Remarks != want || last["outboundTag"] != direct || strings.Contains(string(raw), "geosite:ozon") ||
				!strings.Contains(string(raw), "geosite:ru-blocked") || !strings.Contains(string(raw), "geoip:ru-blocked") ||
				rules[len(rules)-2][key] != proxy {
				t.Errorf("выборочно: %v", s)
			}
			idx := slices.IndexFunc(rules, func(r map[string]any) bool { return r["domain"] != nil })
			if idx < 0 || idx >= len(rules)-3 {
				t.Fatalf("ожидалось правило доменов перед IP: %s", raw)
			}
			domains := rules[idx]
			if domains[key] != proxy || !reflect.DeepEqual(domains["domain"], append(wantSelectiveSites(), "domain:onlyfans.com")) {
				t.Errorf("неверный маршрут доменов через VPN: %v", domains)
			}
		} else if i >= 2 {
			want := []string{"🛡️ Без правил · Германия", "🛡️ Без правил · Германия (2)"}[i-2]
			bypass := rules[len(rules)-2]
			if s.Remarks != want || last[key] != proxy || len(rules) != 4+i%2 ||
				bypass["outboundTag"] != direct || !reflect.DeepEqual(bypass["ip"], []any{"geoip:private"}) {
				t.Errorf("весь интернет через VPN: %v", s)
			}
		} else {
			want := []string{"🛡️ С правилами · Германия", "🛡️ С правилами · Германия (2)"}[i]
			bypass := rules[len(rules)-2]
			if s.Remarks != want || last[key] != proxy || strings.Contains(string(raw), "ru-blocked") ||
				bypass["outboundTag"] != direct || !reflect.DeepEqual(bypass["ip"], []any{"geoip:private", "geoip:ru-whitelist"}) {
				t.Errorf("белый список напрямую, остальное через VPN: %v", s)
			}
			domains := rules[len(rules)-3]
			tags, _ := domains["domain"].([]any)
			if domains["outboundTag"] != direct || domains["ip"] != nil {
				t.Fatalf("ожидалось отдельное правило прямого доступа по доменам перед IP: %v", domains)
			}
			for _, tag := range []string{
				"geosite:ozon", "geosite:wildberries", "geosite:yandex", "geosite:vk", "geosite:avito", "geosite:2gis",
				"domain:gosuslugi.ru", "domain:max.ru", "domain:pochta.ru", "domain:rzd.ru", "domain:magnit.ru", "domain:samokat.ru",
				"domain:megafon.ru", "domain:s7.ru", "domain:pobeda.aero", "domain:aeroflot.ru", "domain:cdek.ru", "domain:tutu.ru",
				"domain:okmarket.ru", "domain:okeydostavka.ru", "domain:kuper.ru", "domain:sbermarket.ru", "domain:vkusvill.ru",
				"domain:5ka.ru", "domain:perekrestok.ru", "domain:x5id.ru", "full:x5m.x5.ru",
				"domain:lenta.com", "domain:auchan.ru", "domain:metro-cc.ru", "domain:dodopizza.ru", "domain:vkusnoitochka.ru",
				"full:qr.nspk.ru",
				"domain:alfabank.ru", "domain:vtb.ru", "domain:psbank.ru", "domain:gazprombank.ru", "domain:mtsbank.ru", "domain:otpbank.ru",
			} {
				if !slices.Contains(tags, any(tag)) {
					t.Errorf("нет прямого маршрута для %s: %v", tag, tags)
				}
			}
		}
	}
	advance(5 * time.Minute)
	b.status = http.StatusBadGateway
	if got := get(t, h, "/sub/id").Body.String(); got != rec.Body.String() {
		t.Error("маршрутизация изменилась при выдаче из памяти")
	}
}

func TestRoutingConfigErrors(t *testing.T) {
	for name, tc := range map[string]struct{ source, mode string }{
		"неизвестный профиль": {"bad|https://host/secret", "1"},
		"нет адреса":          {"full|", "1"},
		"неверный адрес":      {"selective|secret", "1"},
		"без JSON":            {"full|https://host/secret", "0"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadConfig(func(k string) string {
				return map[string]string{"EXTERNAL_SUBSCRIPTIONS": tc.source, "EXTERNAL_SUBSCRIPTIONS_JSON": tc.mode}[k]
			})
			if err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatalf("ошибка: %v", err)
			}
		})
	}
}

func TestRoutingIsolation(t *testing.T) {
	down := newSource(t, 502, "")
	plain := newSource(t, 200, `[{"remarks":"Без изменений"}]`)
	full := newSource(t, 200, strings.Replace(simpleServer, "Германия", "🛡️ Германия", 1))
	c := routedConfig(t, "selective|"+down.URL+" "+plain.URL+" full|"+full.URL)
	rec := get(t, newHandler(c, newFetcher(testLog), testLog), "/sub/id")
	var profiles []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &profiles); err != nil || len(profiles) != 3 || len(profiles[2]) != 1 ||
		profiles[0]["remarks"] != "🛡️ С правилами · Германия" || profiles[1]["remarks"] != "🛡️ Без правил · Германия" {
		t.Fatalf("смешаны профили источников: %s", rec.Body)
	}
}

func TestUnsupportedRouting(t *testing.T) {
	for name, body := range map[string]string{
		"нет VPN":            `[{"outbounds":[{"protocol":"freedom","tag":"direct"}]}]`,
		"нет прямого выхода": `[{"outbounds":[{"protocol":"vless","tag":"vpn"}]}]`,
		"нет основного балансировщика": strings.Replace(balancedServer, `"network":"tcp,udp"`, `"port":"80"`, 1),
		"пустые конфигурации":          `[null,{},1]`,
	} {
		t.Run(name, func(t *testing.T) {
			source := newSource(t, http.StatusOK, body)
			c := routedConfig(t, "full|"+source.URL+"/secret")
			rec := get(t, newHandler(c, newFetcher(testLog), testLog), "/sub/id")
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("код %d, ожидался 502", rec.Code)
			}
		})
	}
}

func TestSingleBalancer(t *testing.T) {
	body := strings.Replace(simpleServer, `"rules":[`, `"balancers":[{"tag":"auto","selector":["vpn"]}],"rules":[`, 1)
	source := newSource(t, http.StatusOK, "[{},"+body+"]")
	c := routedConfig(t, "full|"+source.URL)
	rec := get(t, newHandler(c, newFetcher(testLog), testLog), "/sub/id")
	var servers []struct {
		Routing struct{ Rules []map[string]any }
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &servers); err != nil || len(servers) != 2 {
		t.Fatalf("серверов %d, ошибка %v", len(servers), err)
	}
	rules := servers[0].Routing.Rules
	if rules[0]["balancerTag"] != "auto" || rules[len(rules)-1]["balancerTag"] != "auto" {
		t.Fatalf("не использован балансировщик: %v", rules)
	}
}
