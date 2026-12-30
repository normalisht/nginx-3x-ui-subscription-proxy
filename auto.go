package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

type autoNode struct {
	address  string
	outbound map[string]any
	inbounds []any
}

type autoGroups struct {
	selective routingProfile
	countries []string
	nodes     map[string][]autoNode
	seen      map[string]bool
}

var countryFlag = regexp.MustCompile(`[🇦-🇿]{2}`)

func autoCountry(name string) string {
	flags := countryFlag.FindAllString(name, 2)
	if len(flags) != 1 {
		return ""
	}
	// Два региональных индикатора флага кодируют двухбуквенный код страны.
	r := []rune(flags[0])
	code := string([]rune{'A' + r[0] - '🇦', 'A' + r[1] - '🇦'})
	region, err := language.ParseRegion(code)
	if err != nil || !region.IsCountry() {
		return ""
	}
	return flags[0] + " " + display.Russian.Regions().Name(region)
}

// Выходы из цепочек и готовых балансировщиков зависят от других тегов исходной конфигурации.
func standaloneNode(server map[string]any) (autoNode, bool) {
	var node autoNode
	node.inbounds, _ = server["inbounds"].([]any)
	routing, _ := server["routing"].(map[string]any)
	balancers, _ := routing["balancers"].([]any)
	if len(node.inbounds) == 0 || len(balancers) != 0 {
		return node, false
	}
	outbounds, _ := server["outbounds"].([]any)
	for _, raw := range outbounds {
		out, _ := raw.(map[string]any)
		switch out["protocol"] {
		case "freedom", "blackhole", "dns":
			continue
		case "loopback":
			return node, false
		}
		stream, _ := out["streamSettings"].(map[string]any)
		sockopt, _ := stream["sockopt"].(map[string]any)
		if node.outbound != nil || out["proxySettings"] != nil || sockopt["dialerProxy"] != nil {
			return node, false
		}
		node.outbound = maps.Clone(out)
		delete(node.outbound, "tag")
		settings, _ := out["settings"].(map[string]any)
		for _, key := range []string{"vnext", "servers"} {
			if list, ok := settings[key].([]any); ok {
				if len(list) != 1 {
					return node, false
				}
				settings, _ = list[0].(map[string]any)
				break
			}
		}
		node.address, _ = settings["address"].(string)
	}
	return node, node.address != ""
}

func (g *autoGroups) add(p routingProfile, servers []any) []any {
	if g.nodes == nil {
		g.selective = p
		g.nodes = make(map[string][]autoNode)
		g.seen = make(map[string]bool)
	}
	kept := servers[:0]
	for _, raw := range servers {
		server, _ := raw.(map[string]any)
		name, _ := server["remarks"].(string)
		country := autoCountry(name)
		node, ok := standaloneNode(server)
		if country == "" || !ok {
			kept = append(kept, raw)
			continue
		}
		// В обычном списке важны все настройки профиля, кроме названия внутри одной страны.
		profile := maps.Clone(server)
		profile["remarks"] = country
		if key, err := json.Marshal(profile); err == nil {
			if g.seen[string(key)] {
				continue
			}
			g.seen[string(key)] = true
		}
		// В «Авто» одинаковые выходы должны проверяться один раз даже при разных входах.
		nodes := g.nodes[country]
		if len(nodes) == 0 {
			g.countries = append(g.countries, country)
		}
		if !slices.ContainsFunc(nodes, func(n autoNode) bool {
			return n.address == node.address && reflect.DeepEqual(n.outbound, node.outbound)
		}) {
			g.nodes[country] = append(nodes, node)
		}
		kept = append(kept, raw)
	}
	return kept
}

func compareCountries(a, b string) int {
	// В названии группы первым стоит флаг, сортируем по русскому названию.
	_, left, _ := strings.Cut(a, " ")
	_, right, _ := strings.Cut(b, " ")
	return strings.Compare(left, right)
}

func sortByCountry(servers []any) {
	type entry struct {
		country string
		server  any
	}
	entries := make([]entry, len(servers))
	for i, raw := range servers {
		server, _ := raw.(map[string]any)
		name, _ := server["remarks"].(string)
		entries[i] = entry{autoCountry(name), raw}
	}
	slices.SortStableFunc(entries, func(a, b entry) int {
		return compareCountries(a.country, b.country)
	})
	for i, e := range entries {
		servers[i] = e.server
	}
}

func globalCandidates(nodes []autoNode) []autoNode {
	const limit = 5
	selected := make([]autoNode, 0, limit)
	var alternatives []autoNode
	// Сначала разные адреса, затем отличающиеся варианты подключения к ним.
	for _, n := range nodes {
		if slices.ContainsFunc(selected, func(s autoNode) bool { return strings.EqualFold(s.address, n.address) }) {
			if len(alternatives) < limit {
				alternatives = append(alternatives, n)
			}
			continue
		}
		selected = append(selected, n)
		if len(selected) == limit {
			return selected
		}
	}
	return append(selected, alternatives[:min(limit-len(selected), len(alternatives))]...)
}

func (g *autoGroups) withProfiles(shields []any) []any {
	if len(g.countries) == 0 {
		return shields
	}
	var global []autoNode
	for _, country := range g.countries {
		global = append(global, globalCandidates(g.nodes[country])...)
	}
	// Сортировка названий не должна менять резервный выход общего профиля.
	slices.SortFunc(g.countries, compareCountries)
	all := g.selective.allTraffic()
	result := make([]any, 0, len(shields)+2*(len(g.countries)+1))
	result = append(result, g.selective.autoProfile("⚡ Авто · С правилами", global))
	for _, country := range g.countries {
		result = append(result, g.selective.autoProfile(country+" · Авто · С правилами", g.nodes[country]))
	}
	result = append(result, shields...)
	result = append(result, all.autoProfile("🌐 Авто · Без правил", global))
	for _, country := range g.countries {
		result = append(result, all.autoProfile("🌐 "+country+" · Авто · Без правил", g.nodes[country]))
	}
	return result
}

func (p routingProfile) autoProfile(name string, nodes []autoNode) map[string]any {
	const prefix = "node-"
	selector := []string{prefix}
	outbounds := make([]any, 0, len(nodes)+2)
	for i, n := range nodes {
		out := maps.Clone(n.outbound)
		out["tag"] = fmt.Sprintf("%s%d", prefix, i+1)
		outbounds = append(outbounds, out)
	}
	outbounds = append(outbounds,
		map[string]any{"protocol": "freedom", "tag": "direct"},
		map[string]any{"protocol": "dns", "tag": "dns-out"},
	)
	// До первых замеров и при отказе всей группы резервом остаётся VPN, без обхода туннеля.
	routing := map[string]any{"balancers": []any{map[string]any{
		"tag": "auto", "selector": selector, "strategy": map[string]string{"type": "leastPing"}, "fallbackTag": prefix + "1",
	}}}
	server := map[string]any{
		"remarks": name, "inbounds": nodes[0].inbounds, "outbounds": outbounds, "routing": routing,
		"stats": map[string]any{},
		"burstObservatory": map[string]any{
			"subjectSelector": selector,
			"pingConfig": map[string]any{
				"destination": "https://connectivitycheck.gstatic.com/generate_204",
				"interval":    "1m", "sampling": 1, "timeout": "5s",
			},
		},
	}
	p.setRules(server, routing, exits{
		proxy:  routeTarget{"balancerTag", "auto"},
		direct: routeTarget{"outboundTag", "direct"},
		dns:    routeTarget{"outboundTag", "dns-out"},
	})
	return server
}
