package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

type vlessOutbound struct {
	Protocol, Tag string
	ProxySettings json.RawMessage
	Settings      struct {
		Vnext []struct {
			Address string
			Port    uint16
			Users   []struct{ ID, Flow, Encryption string }
		}
	}
	StreamSettings struct {
		Network, Security string
		Sockopt           struct{ DialerProxy string }
		FinalMask         json.RawMessage
		TCPSettings       struct{ Header struct{ Type string } }
		TLSSettings       struct {
			ServerName, Fingerprint                    string
			ALPN                                       []string
			PinnedPeerCertSha256, VerifyPeerCertByName json.RawMessage
		}
		RealitySettings struct{ ServerName, Fingerprint, PublicKey, ShortID string }
		GRPCSettings    struct {
			ServiceName, Authority string
			MultiMode              bool
		}
	}
}

func (o vlessOutbound) link() string {
	s := o.StreamSettings
	if len(o.Settings.Vnext) != 1 || o.ProxySettings != nil || s.Sockopt.DialerProxy != "" || s.FinalMask != nil {
		return ""
	}
	v := o.Settings.Vnext[0]
	if v.Address == "" || v.Address == "0.0.0.0" || v.Port == 0 || len(v.Users) != 1 {
		return ""
	}
	user := v.Users[0]
	if user.ID == "" || (user.Encryption != "" && user.Encryption != "none") {
		return ""
	}
	q := url.Values{"encryption": {"none"}, "security": {s.Security}}
	add := func(key, value string) {
		if value != "" {
			q.Set(key, value)
		}
	}
	add("flow", user.Flow)
	switch s.Network {
	case "", "tcp", "raw":
		if h := s.TCPSettings.Header.Type; h != "" && h != "none" {
			return ""
		}
		q.Set("type", "tcp")
	case "grpc":
		if s.GRPCSettings.MultiMode || s.GRPCSettings.Authority != "" {
			return ""
		}
		q.Set("type", "grpc")
		add("serviceName", s.GRPCSettings.ServiceName)
	default:
		return ""
	}
	switch s.Security {
	case "reality":
		r := s.RealitySettings
		if r.PublicKey == "" || r.ServerName == "" {
			return ""
		}
		add("sni", r.ServerName)
		add("fp", r.Fingerprint)
		add("pbk", r.PublicKey)
		add("sid", r.ShortID)
	case "tls":
		t := s.TLSSettings
		// Podkop не переносит привязку сертификата и отдельное имя проверки из VLESS URI.
		if t.PinnedPeerCertSha256 != nil || t.VerifyPeerCertByName != nil {
			return ""
		}
		add("sni", t.ServerName)
		add("fp", t.Fingerprint)
		add("alpn", strings.Join(t.ALPN, ","))
	default:
		return ""
	}
	u := url.URL{Scheme: "vless", User: url.User(user.ID), Host: net.JoinHostPort(v.Address, strconv.Itoa(int(v.Port))), RawQuery: q.Encode()}
	return u.String()
}

type routerServer struct {
	Remarks   string
	Outbounds []vlessOutbound
	Routing   struct{ Balancers []json.RawMessage }
}

func (s routerServer) primary(full bool) string {
	if !full && len(s.Routing.Balancers) > 0 {
		return ""
	}
	var proxy *vlessOutbound
	for i := range s.Outbounds {
		o := &s.Outbounds[i]
		switch o.Protocol {
		case "freedom", "dns", "blackhole":
			continue
		case "vless":
			// У full провайдер хранит резервные выходы отдельно от основного proxy.
			if full && o.Tag == "proxy" {
				return o.link()
			}
			if proxy != nil {
				return ""
			}
			proxy = o
		default:
			if !full {
				return ""
			}
		}
	}
	if proxy == nil {
		return ""
	}
	return proxy.link()
}

func (f *fetcher) obhodiq(ctx context.Context, c config) string {
	var groups [2][]string
	seen := map[string]bool{}
	for i, raw := range f.fetchAll(ctx, c.External, c.ExternalHeaders, true) {
		p, ok := c.Profiles[i]
		if !ok || raw == "" {
			continue
		}
		if strings.HasPrefix(raw, "{") {
			raw = "[" + raw + "]"
		}
		var servers []routerServer
		if json.Unmarshal([]byte(raw), &servers) != nil {
			continue
		}
		for _, s := range servers {
			link := s.primary(p.full)
			if link == "" || seen[link] {
				continue
			}
			seen[link] = true
			group, name := 0, autoCountry(s.Remarks)
			if name == "" {
				name = "VPN"
			}
			if p.full {
				group, name = 1, "🛡️ Белые списки"
			}
			// Obhodiq оставляет только один URL для каждого имени.
			label := fmt.Sprintf("%s · %02d", name, len(groups[group])+1)
			groups[group] = append(groups[group], link+"#"+url.PathEscape(label))
		}
	}
	return strings.Join(append(groups[0], groups[1]...), "\n")
}
