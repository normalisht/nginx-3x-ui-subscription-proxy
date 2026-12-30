package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

func geoBytes(field protowire.Number, b []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, field, protowire.BytesType), b)
}

func geoGroup(name string, items ...[]byte) []byte {
	b := geoBytes(1, []byte(name))
	for _, item := range items {
		b = append(b, geoBytes(2, item)...)
	}
	return geoBytes(1, b)
}

func TestPodkop(t *testing.T) {
	sites := geoGroup("TEST", append([]byte{8, 2}, geoBytes(2, []byte("example.org"))...), append([]byte{8, 3}, geoBytes(2, []byte("one.test"))...), append([]byte{8, 1}, geoBytes(2, []byte("^demo$"))...))
	ips := geoGroup("NET", append(geoBytes(1, []byte{1, 2, 3, 4}), 16, 24), append(geoBytes(1, make([]byte, 16)), 16, 64))
	a := newSource(t, 200, string(sites))
	b := newSource(t, 200, string(ips))
	p := routingProfile{ProxyDomains: []string{"geosite:test", "domain:extra.test"}, ProxyIPs: []string{"geoip:net"}}
	f := newFetcher(testLog)
	c := config{Profiles: map[int]routingProfile{0: p}, GeoProfile: geoProfile{geoURLs: geoURLs{GeoSite: a.URL, GeoIP: b.URL}}}
	h := newHandler(c, f, testLog)
	if got := get(t, h, "/routing/podkop/domains.json").Code; got != 503 {
		t.Fatal(got)
	}
	l := &f.podkop
	l.client = a.Client()
	l.cache = t.TempDir() + "/podkop.json"
	if !l.refresh(t.Context(), p, c.GeoProfile.geoURLs, testLog) {
		t.Fatal("не удалось собрать правила")
	}
	a.body = string(geoGroup("OTHER", geoBytes(2, []byte("bad"))))
	if l.refresh(t.Context(), p, c.GeoProfile.geoURLs, testLog) {
		t.Fatal("принята база без требуемой группы")
	}
	for path, want := range map[string][]string{
		"domains": {"domain_suffix", "example.org", "extra.test", "domain_regex", "^demo$", "one.test"},
		"subnets": {"ip_cidr", "1.2.3.0/24"},
	} {
		r := get(t, h, "/routing/podkop/"+path+".json")
		if r.Code != http.StatusOK || !json.Valid(r.Body.Bytes()) || strings.Contains(r.Body.String(), "::") {
			t.Fatal("неверный список", path)
		}
		for _, s := range want {
			if !strings.Contains(r.Body.String(), s) {
				t.Errorf("нет %s", s)
			}
		}
	}
}

func TestInvalidGeodata(t *testing.T) {
	valid := geoGroup("OK", geoBytes(2, []byte("example.org")))
	for name, raw := range map[string][]byte{
		"обрыв в начале":              {10, 128},
		"обрыв в нужной группе":       valid[:len(valid)-1],
		"обрыв в пропускаемой группе": append(valid, 10, 10, 10, 1, 'X'),
		"нет записей":                 geoGroup("OK"),
		"неизвестный тип домена":      geoGroup("OK", append([]byte{8, 4}, geoBytes(2, []byte("x"))...)),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseGeodata(strings.NewReader(string(raw)), []string{"geosite:ok"}, false); err == nil {
				t.Fatal("принята повреждённая геобаза")
			}
		})
	}
}
