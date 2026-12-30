package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
)

type routingProfile struct {
	full           bool
	DNSServers     []string
	DirectDomains  []string
	FarestzEnabled bool
	FarestzExclude []string
	DirectIPs      []string
	ProxyDomains   []string
	ProxyIPs       []string
}

func loadRoutingProfile(name string) (routingProfile, error) {
	var p routingProfile
	if name != "selective" && name != "full" {
		return p, errors.New("ожидался профиль selective или full")
	}
	raw, err := os.ReadFile(filepath.Join("routing", name+".json"))
	if err != nil {
		return p, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil || !json.Valid(raw) || len(p.DNSServers) == 0 {
		return p, errors.New("неверный файл профиля маршрутизации или не задан DNS")
	}
	p.full = name == "full"
	for _, domain := range p.FarestzExclude {
		if !validDomain(domain) {
			return p, errors.New("неверный домен в farestzExclude")
		}
	}
	if !p.full && len(p.ProxyDomains)+len(p.ProxyIPs) == 0 {
		return p, errors.New("в selective не заданы домены или IP для VPN")
	}
	return p, nil
}

type routeTarget struct {
	key, tag string
}

func (t routeTarget) rule(field string, value any) map[string]any {
	return map[string]any{"type": "field", field: value, t.key: t.tag}
}

type exits struct {
	proxy     routeTarget
	direct    routeTarget
	dns       routeTarget
	loopRules []any
}

// В конфигурациях с резервным балансировщиком основной задан общим правилом,
// а при отказе loopback возвращает соединение с отдельным inboundTag.
func findExits(server, routing map[string]any) (exits, error) {
	var e exits
	outbounds, _ := server["outbounds"].([]any)
	loops := map[string]bool{}
	for _, raw := range outbounds {
		out, _ := raw.(map[string]any)
		tag, _ := out["tag"].(string)
		if tag == "" {
			continue
		}
		target := routeTarget{"outboundTag", tag}
		switch out["protocol"] {
		case "freedom":
			if e.direct.tag == "" {
				e.direct = target
			}
		case "dns":
			e.dns = target
		case "loopback":
			settings, _ := out["settings"].(map[string]any)
			if in, _ := settings["inboundTag"].(string); in != "" {
				loops[in] = true
			}
		case "vless", "vmess", "trojan", "shadowsocks", "wireguard", "socks", "http", "hysteria", "hysteria2":
			if e.proxy.tag == "" {
				e.proxy = target
			}
		}
	}
	var mainBalancer string
	rules, _ := routing["rules"].([]any)
	for _, raw := range rules {
		rule, _ := raw.(map[string]any)
		inbounds, _ := rule["inboundTag"].([]any)
		if len(inbounds) == 1 {
			if tag, _ := inbounds[0].(string); loops[tag] {
				e.loopRules = append(e.loopRules, rule)
			}
		}
		if mainBalancer == "" && (rule["network"] == "tcp,udp" || rule["network"] == "udp,tcp") &&
			len(inbounds) == 0 && rule["domain"] == nil && rule["ip"] == nil && rule["port"] == nil {
			mainBalancer, _ = rule["balancerTag"].(string)
		}
	}
	balancers, _ := routing["balancers"].([]any)
	for _, raw := range balancers {
		b, _ := raw.(map[string]any)
		if tag, _ := b["tag"].(string); tag != "" && (len(balancers) == 1 || tag == mainBalancer) {
			e.proxy = routeTarget{"balancerTag", tag}
		}
	}
	if e.proxy.tag == "" || (len(balancers) > 0 && e.proxy.key != "balancerTag") {
		return e, errors.New("не найден основной выход VPN")
	}
	if e.direct.tag == "" {
		return e, errors.New("не найден прямой выход freedom")
	}
	return e, nil
}

func (p routingProfile) allTraffic() routingProfile {
	return routingProfile{full: true, DNSServers: p.DNSServers, DirectIPs: []string{"geoip:private"}}
}

func (p routingProfile) apply(server map[string]any) (allTraffic map[string]any, err error) {
	routing, _ := server["routing"].(map[string]any)
	e, err := findExits(server, routing)
	if err != nil {
		return nil, err
	}
	if routing == nil {
		routing = map[string]any{}
		server["routing"] = routing
	}
	p.setRules(server, routing, e)
	if !p.full {
		return nil, nil
	}
	// Обоим вариантам нужны те же выходы и резервные балансировщики провайдера.
	allTraffic = maps.Clone(server)
	allRouting := maps.Clone(routing)
	allTraffic["routing"] = allRouting
	allTraffic["dns"] = maps.Clone(server["dns"].(map[string]any))
	p.allTraffic().setRules(allTraffic, allRouting, e)
	name, _ := server["remarks"].(string)
	name = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(name, "🛡️"), "🛡"))
	if name != "" {
		name = " · " + name
	}
	server["remarks"] = "🛡️ С правилами" + name
	allTraffic["remarks"] = "🛡️ Без правил" + name
	return allTraffic, nil
}

func (p routingProfile) setRules(server, routing map[string]any, e exits) {
	dns, _ := server["dns"].(map[string]any)
	if dns == nil {
		dns = map[string]any{}
		server["dns"] = dns
	}
	tag, _ := dns["tag"].(string)
	if tag == "" {
		tag = "subproxy-dns"
	}
	dns["tag"], dns["servers"] = tag, p.DNSServers
	// Запросы встроенного DNS должны уйти в VPN до перехвата порта 53.
	rules := append(e.loopRules, e.proxy.rule("inboundTag", []string{tag}))
	resolver := e.dns
	if resolver.tag == "" {
		resolver = e.proxy
	}
	rules = append(rules, resolver.rule("port", "53"))
	if len(p.ProxyDomains) > 0 {
		rules = append(rules, e.proxy.rule("domain", p.ProxyDomains))
	}
	if len(p.DirectDomains) > 0 {
		rules = append(rules, e.direct.rule("domain", p.DirectDomains))
	}
	if len(p.DirectIPs) > 0 {
		rules = append(rules, e.direct.rule("ip", p.DirectIPs))
	}
	if len(p.ProxyIPs) > 0 {
		rules = append(rules, e.proxy.rule("ip", p.ProxyIPs))
	}
	// При IPIfNonMatch общее правило TCP/UDP сработало бы до проверки IP домена.
	routing["domainStrategy"] = "IPOnDemand"
	if p.full {
		rules = append(rules, e.proxy.rule("network", "tcp,udp"))
	} else {
		rules = append(rules, e.direct.rule("network", "tcp,udp"))
	}
	routing["rules"] = rules
}
