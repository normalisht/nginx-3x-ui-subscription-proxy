package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

func singleNode(name, host string, port int) string {
	return fmt.Sprintf(`{"remarks":%q,"inbounds":[{"protocol":"socks","tag":"in"}],
		"outbounds":[{"protocol":"vless","tag":"vpn","settings":{"vnext":[{"address":%q,"port":%d}]},"streamSettings":{"security":"tls"}},
		{"protocol":"freedom","tag":"local"},{"protocol":"dns","tag":"resolver"}]}`, name, host, port)
}

func TestAutoProfiles(t *testing.T) {
	de1 := singleNode("🇩🇪 Берлин", "de1.example", 443)
	de2 := singleNode("🇩🇪 Франкфурт", "de1.example", 8443)
	de3 := singleNode("🇩🇪 Бонн", "de2.example", 443)
	sg1 := singleNode("Тест 🇸🇬", "sg.example", 443)
	sg2 := singleNode("🇸🇬 Второй", "sg.example", 8443)
	provider := strings.Replace(balancedServer, "Германия", "🇩🇪 Авто", 1)
	a := newSource(t, 200, "["+strings.Join([]string{de1, sg1, de2, provider}, ",")+"]")
	b := newSource(t, 200, "["+de3+","+sg2+"]")
	shield := newSource(t, 200, "["+singleNode("🇵🇱 Польша", "pl.example", 443)+","+singleNode("Второй", "pl2.example", 443)+"]")
	third := newSource(t, 200, singleNode("Третий", "pl3.example", 443))
	plain := newSource(t, 200, singleNode("🇮🇳 Индия", "in.example", 443))
	c := routedConfig(t, "selective|"+a.URL+" full|"+shield.URL+" "+plain.URL+" selective|"+b.URL+" full|"+third.URL)
	f, advance := clockedFetcher(testLog)
	h := newHandler(c, f, testLog)
	rec := get(t, h, "/sub/id")
	var profiles []struct {
		Remarks   string
		Inbounds  []any
		Outbounds []struct {
			Tag, Protocol string
			Settings      struct {
				Vnext []struct {
					Address string
					Port    int
				}
			}
			StreamSettings struct{ Security string }
		}
		Routing struct {
			Balancers []struct {
				Selector         []string
				Tag, FallbackTag string
				Strategy         struct{ Type string }
			}
			Rules []map[string]any
		}
		BurstObservatory struct{ SubjectSelector []string }
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &profiles); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range profiles {
		names = append(names, p.Remarks)
	}
	want := []string{"🛡️ 🇵🇱 Польша", "🛡️ Второй", "🛡️ Третий",
		"⚡ Авто", "🇩🇪 Германия · Авто", "🇸🇬 Сингапур · Авто",
		"🇩🇪 Берлин", "Тест 🇸🇬", "🇩🇪 Франкфурт", "🇩🇪 Авто", "🇮🇳 Индия", "🇩🇪 Бонн", "🇸🇬 Второй",
		"🌐 Авто · Весь трафик", "🌐 🇩🇪 Германия · Авто", "🌐 🇸🇬 Сингапур · Авто"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("порядок профилей: %v", names)
	}
	if profiles[6].Outbounds[0].Tag != "vpn" || len(profiles[9].Routing.Balancers) != 2 {
		t.Fatal("изменились выходы исходных серверов")
	}
	for group, targets := range [][]string{
		{"de1.example:443", "de2.example:443", "sg.example:443", "sg.example:8443"},
		{"de1.example:443", "de1.example:8443", "de2.example:443"},
		{"sg.example:443", "sg.example:8443"},
	} {
		for _, idx := range []int{3 + group, len(profiles) - 3 + group} {
			p := profiles[idx]
			if len(p.Inbounds) == 0 || len(p.Routing.Balancers) != 1 {
				t.Fatalf("неполная конфигурация %s", p.Remarks)
			}
			bal := p.Routing.Balancers[0]
			if bal.Strategy.Type != "leastPing" || len(bal.Selector) != 1 || bal.Selector[0] == "" || !reflect.DeepEqual(bal.Selector, p.BurstObservatory.SubjectSelector) {
				t.Fatalf("балансировщик %s: %v", p.Remarks, bal)
			}
			var got []string
			seen := map[string]bool{}
			for _, o := range p.Outbounds {
				if seen[o.Tag] || (o.Protocol == "vless") != strings.HasPrefix(o.Tag, bal.Selector[0]) {
					t.Fatalf("неверный тег %s", o.Tag)
				}
				seen[o.Tag] = true
				if o.Protocol == "vless" {
					if o.StreamSettings.Security != "tls" {
						t.Fatal("потеряны параметры подключения")
					}
					v := o.Settings.Vnext[0]
					got = append(got, fmt.Sprintf("%s:%d", v.Address, v.Port))
				}
			}
			if !reflect.DeepEqual(got, targets) || !seen[bal.FallbackTag] || !strings.HasPrefix(bal.FallbackTag, bal.Selector[0]) {
				t.Fatalf("%s: %v, резерв %s", p.Remarks, got, bal.FallbackTag)
			}
			rules := p.Routing.Rules
			if rules[0]["balancerTag"] != bal.Tag || bal.Tag == "" {
				t.Fatal("DNS вне VPN")
			}
			last := rules[len(rules)-1]
			raw, _ := json.Marshal(rules)
			if idx == 3+group {
				if last["outboundTag"] != "direct" || rules[2]["balancerTag"] != bal.Tag ||
					!reflect.DeepEqual(rules[2]["domain"], append(wantSelectiveSites(), "domain:onlyfans.com")) || rules[len(rules)-2]["balancerTag"] != bal.Tag {
					t.Errorf("правила selective: %s", raw)
				}
			} else if last["balancerTag"] != bal.Tag || len(rules) != 4 || !reflect.DeepEqual(rules[2]["ip"], []any{"geoip:private"}) || rules[2]["outboundTag"] != "direct" {
				t.Errorf("правила всего трафика: %s", raw)
			}
		}
	}
	advance(5 * time.Minute)
	a.status = http.StatusBadGateway
	if get(t, h, "/sub/id").Body.String() != rec.Body.String() {
		t.Fatal("состав изменился при выдаче из памяти")
	}
}

func TestAutoCandidates(t *testing.T) {
	single := singleNode("🇫🇮 Хельсинки", "fi.example", 443)
	for name, tc := range map[string]struct {
		src   string
		count int
	}{
		"единственный сервер не дублируется": {single, 5},
		"нет флага":            {strings.ReplaceAll(single, "🇫🇮", ""), 1},
		"два флага":            {strings.ReplaceAll(single, "🇫🇮", "🇫🇮 🇩🇪"), 1},
		"готовая балансировка": {strings.ReplaceAll(balancedServer, "Германия", "🇩🇪 Авто"), 1},
		"цепочка выходов":      {strings.Replace(single, `"security":"tls"`, `"security":"tls","sockopt":{"dialerProxy":"local"}`, 1), 1},
	} {
		t.Run(name, func(t *testing.T) {
			src := newSource(t, 200, tc.src)
			c := routedConfig(t, "selective|"+src.URL)
			rec := get(t, newHandler(c, newFetcher(testLog), testLog), "/sub/id")
			var profiles []struct{ Outbounds []struct{ Protocol string } }
			if err := json.Unmarshal(rec.Body.Bytes(), &profiles); err != nil || len(profiles) != tc.count {
				t.Fatalf("профилей %d, ожидалось %d, ошибка %v", len(profiles), tc.count, err)
			}
			if tc.count > 1 {
				for _, p := range profiles {
					n := 0
					for _, o := range p.Outbounds {
						if o.Protocol == "vless" {
							n++
						}
					}
					if n != 1 {
						t.Errorf("ожидался один сервер, получено %d", n)
					}
				}
			}
		})
	}
}
