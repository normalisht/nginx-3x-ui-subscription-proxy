package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

type geoURLs struct {
	GeoIP   string `json:"Geoipurl"`
	GeoSite string `json:"Geositeurl"`
}

// Happ выбирает секции геобаз по одному профилю на всю подписку,
// даже если каждый сервер использует собственные правила Xray.
type geoProfile struct {
	geoURLs
	Name          string
	UseChunkFiles string
	LastUpdated   string
	DirectIP      []string `json:"DirectIp"`
	DirectSites   []string `json:"DirectSites,omitempty"`
	ProxyIP       []string `json:"ProxyIp"`
	ProxySites    []string
}

func loadGeoProfile(dir string, profiles map[int]routingProfile) (geoProfile, error) {
	var p geoProfile
	raw, err := os.ReadFile(filepath.Join(dir, "routing.json"))
	if errors.Is(err, os.ErrNotExist) && dir == "/srv/routing" {
		// Вне Docker файл лежит в корне проекта. Отдавать весь этот каталог через /routing/ нельзя.
		raw, err = os.ReadFile("routing.json")
	}
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(raw, &p.geoURLs); err != nil {
		return p, err
	}
	for _, address := range []string{p.GeoIP, p.GeoSite} {
		u, err := url.Parse(address)
		if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return p, errors.New("нужны адреса Geoipurl и Geositeurl с протоколом HTTP или HTTPS")
		}
	}
	p.Name, p.UseChunkFiles = "NormanProject", "true"
	p.DirectIP, p.ProxyIP, p.ProxySites = []string{}, []string{}, []string{}
	for _, i := range slices.Sorted(maps.Keys(profiles)) {
		r := profiles[i]
		p.DirectIP = appendGeoTags(p.DirectIP, r.DirectIPs, "geoip:")
		p.DirectSites = appendGeoTags(p.DirectSites, r.DirectDomains, "geosite:")
		p.ProxyIP = appendGeoTags(p.ProxyIP, r.ProxyIPs, "geoip:")
		p.ProxySites = appendGeoTags(p.ProxySites, r.ProxyDomains, "geosite:")
	}
	return p, nil
}

func appendGeoTags(tags, rules []string, prefix string) []string {
	for _, rule := range rules {
		if strings.HasPrefix(rule, prefix) && !slices.Contains(tags, rule) {
			tags = append(tags, rule)
		}
	}
	return tags
}

func (p geoProfile) header(now time.Time) (string, error) {
	// Новая метка заставляет Happ повторно скачивать базы при обновлении подписки.
	p.LastUpdated = strconv.FormatInt(now.UTC().Truncate(24*time.Hour).Unix(), 10)
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	return "happ://routing/onadd/" + base64.StdEncoding.EncodeToString(raw), nil
}
