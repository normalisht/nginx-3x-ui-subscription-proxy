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
	a := newSource(t, 200, "["+strings.Join([]string{sg1, de1, de2, provider}, ",")+"]")
	b := newSource(t, 200, "["+de3+","+sg2+"]")
	shield := newSource(t, 200, "["+singleNode("🇵🇱 Польша", "pl.example", 443)+","+singleNode("Второй", "pl2.example", 443)+"]")
	third := newSource(t, 200, singleNode("Третий", "pl3.example", 443))
	plain := newSource(t, 200, "["+singleNode("🇬🇧 Великобритания", "gb.example", 443)+","+singleNode("Без страны", "plain.example", 443)+"]")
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
	want := []string{"🛡️ С правилами · Второй", "🛡️ С правилами · Третий", "🛡️ С правилами · 🇵🇱 Польша",
		"⚡ Авто · С правилами", "🇩🇪 Германия · Авто · С правилами", "🇸🇬 Сингапур · Авто · С правилами",
		"🛡️ Без правил · Второй", "🛡️ Без правил · Третий", "🛡️ Без правил · 🇵🇱 Польша",
		"🌐 Авто · Без правил", "🌐 🇩🇪 Германия · Авто · Без правил", "🌐 🇸🇬 Сингапур · Авто · Без правил",
		"Без страны", "🇬🇧 Великобритания", "🇩🇪 Берлин", "🇩🇪 Франкфурт", "🇩🇪 Авто", "🇩🇪 Бонн", "Тест 🇸🇬", "🇸🇬 Второй"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("порядок профилей: %v", names)
	}
	if profiles[14].Outbounds[0].Tag != "vpn" || len(profiles[16].Routing.Balancers) != 2 {
		t.Fatal("изменились выходы исходных серверов")
	}
	for group, targets := range [][]string{
		{"sg.example:443", "sg.example:8443", "de1.example:443", "de2.example:443", "de1.example:8443"},
		{"de1.example:443", "de1.example:8443", "de2.example:443"},
		{"sg.example:443", "sg.example:8443"},
	} {
		for _, idx := range []int{3 + group, 9 + group} {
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

func TestGlobalCountryLimit(t *testing.T) {
	nodes := []string{
		singleNode("🇯🇵 Первый", "a.example", 443),
		singleNode("🇯🇵 Повтор", "a.example", 443),
		singleNode("🇯🇵 Другой порт", "a.example", 8443),
	}
	for _, host := range []string{"b", "c", "d", "e", "f"} {
		nodes = append(nodes, singleNode("🇯🇵 Япония", host+".example", 443))
	}
	src := newSource(t, 200, "["+strings.Join(nodes, ",")+"]")
	c := routedConfig(t, "selective|"+src.URL)
	rec := get(t, newHandler(c, newFetcher(testLog), testLog), "/sub/id")
	var profiles []struct {
		Outbounds []struct {
			Settings struct{ Vnext []struct{ Address string } }
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &profiles); err != nil || len(profiles) != len(nodes)-1+4 {
		t.Fatalf("профилей %d, ошибка %v", len(profiles), err)
	}
	for _, i := range []int{0, 2} {
		var got []string
		for _, out := range profiles[i].Outbounds {
			if len(out.Settings.Vnext) > 0 {
				got = append(got, out.Settings.Vnext[0].Address)
			}
		}
		if !reflect.DeepEqual(got, []string{"a.example", "b.example", "c.example", "d.example", "e.example"}) {
			t.Errorf("ожидались пять разных адресов, получены %v", got)
		}
		if len(profiles[i+1].Outbounds) != len(nodes)-1+2 {
			t.Error("лимит общего профиля затронул страновую группу")
		}
	}
}

func TestCountryDuplicates(t *testing.T) {
	first := singleNode("🇩🇪 Первый", "same.example", 443)
	duplicate := singleNode("🇩🇪 Копия", "same.example", 443)
	otherCountry := singleNode("🇯🇵 Япония", "same.example", 443)
	otherTLS := strings.Replace(singleNode("🇩🇪 Другой TLS", "same.example", 443), `"security":"tls"`, `"security":"tls","tlsSettings":{"serverName":"other.example"}`, 1)
	otherInbound := strings.Replace(singleNode("🇩🇪 Другой вход", "same.example", 443), `"tag":"in"`, `"tag":"other"`, 1)
	noCountry := singleNode("Без флага", "same.example", 443)
	a := newSource(t, 200, "["+strings.Join([]string{first, duplicate, noCountry}, ",")+"]")
	b := newSource(t, 200, "["+strings.Join([]string{duplicate, otherCountry, otherTLS, otherInbound, noCountry}, ",")+"]")
	c := routedConfig(t, "selective|"+a.URL+" selective|"+b.URL)
	rec := get(t, newHandler(c, newFetcher(testLog), testLog), "/sub/id")
	var profiles []struct {
		Remarks   string
		Outbounds []struct{ Protocol string }
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &profiles); err != nil || len(profiles) != 12 {
		t.Fatalf("профилей %d, ошибка %v", len(profiles), err)
	}
	for i, want := range []int{3, 2, 1, 3, 2, 1} {
		got := 0
		for _, o := range profiles[i].Outbounds {
			if o.Protocol == "vless" {
				got++
			}
		}
		if got != want {
			t.Errorf("%s: выходов %d, ожидалось %d", profiles[i].Remarks, got, want)
		}
	}
	var names []string
	for _, p := range profiles[6:] {
		names = append(names, p.Remarks)
	}
	if !reflect.DeepEqual(names, []string{"Без флага", "Без флага (2)", "🇩🇪 Первый", "🇩🇪 Другой TLS", "🇩🇪 Другой вход", "🇯🇵 Япония"}) {
		t.Errorf("исходные профили: %v", names)
	}
}
