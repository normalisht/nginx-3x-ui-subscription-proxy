package main

import (
	"fmt"
	"maps"
	"reflect"
	"regexp"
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

func (g *autoGroups) add(p routingProfile, servers []any) {
	if g.nodes == nil {
		g.selective = p
		g.nodes = make(map[string][]autoNode)
	}
	for _, raw := range servers {
		server, _ := raw.(map[string]any)
		name, _ := server["remarks"].(string)
		country := autoCountry(name)
		if country == "" {
			continue
		}
		node, ok := standaloneNode(server)
		if !ok {
			continue
		}
		if len(g.nodes[country]) == 0 {
			g.countries = append(g.countries, country)
		}
		g.nodes[country] = append(g.nodes[country], node)
	}
}

// Предпочитаем два разных адреса. Если адрес один, берём другой вариант подключения к нему.
func countryPair(nodes []autoNode) []autoNode {
	first := nodes[0]
	pair := []autoNode{first}
	for _, n := range nodes[1:] {
		if !strings.EqualFold(n.address, first.address) {
			return []autoNode{first, n}
		}
		if len(pair) == 1 && !reflect.DeepEqual(first.outbound, n.outbound) {
			pair = append(pair, n)
		}
	}
	return pair
}

func (g *autoGroups) withProfiles(original []any) []any {
	if len(g.countries) == 0 {
		return original
	}
	var global []autoNode
	for _, country := range g.countries {
		global = append(global, countryPair(g.nodes[country])...)
	}
	// В отличие от профиля со щитом, здесь нет исключений для белого списка операторов.
	all := routingProfile{full: true, DNSServers: g.selective.DNSServers, DirectIPs: []string{"geoip:private"}}
	result := make([]any, 0, len(original)+2*(len(g.countries)+1))
	result = append(result, g.selective.autoProfile("⚡ Авто", global))
	for _, country := range g.countries {
		result = append(result, g.selective.autoProfile(country+" · Авто", g.nodes[country]))
	}
	result = append(result, original...)
	result = append(result, all.autoProfile("🌐 Авто · Весь трафик", global))
	for _, country := range g.countries {
		result = append(result, all.autoProfile("🌐 "+country+" · Авто", g.nodes[country]))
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
