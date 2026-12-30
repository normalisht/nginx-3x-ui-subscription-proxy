package main

import (
	"net/url"
	"strings"
	"testing"
)

func TestObhodiq(t *testing.T) {
	node := func(name string) string {
		raw := singleNode(name, "de.example", 443)
		raw = strings.Replace(raw, `"port":443`, `"port":443,"users":[{"id":"test-user","flow":"xtls-rprx-vision"}]`, 1)
		return strings.Replace(raw, `"security":"tls"`, `"security":"reality","network":"tcp","realitySettings":{"serverName":"example.org","shortId":"ab","publicKey":"key","fingerprint":"chrome"}`, 1)
	}
	one := node("🇩🇪 Тест")
	alt := strings.Replace(one, "443", "8443", 1)
	pinned := strings.Replace(one, `"security":"reality"`, `"security":"tls","tlsSettings":{"pinnedPeerCertSha256":["pin"]}`, 1)
	a := newSource(t, 200, "["+strings.Join([]string{one, node("🇩🇪 Копия"), alt, pinned, balancedServer}, ",")+"]")
	b := newSource(t, 200, strings.Replace(node("Белые списки"), "de.example", "wl.example", 1))
	c := routedConfig(t, "selective|"+a.URL+" full|"+b.URL)
	c.AllowedIDs = []string{"ok"}
	h := newHandler(c, newFetcher(testLog), testLog)
	if got := get(t, h, "/sub/no?format=obhodiq").Code; got != 404 {
		t.Fatal(got)
	}
	rec := get(t, h, "/sub/ok?format=obhodiq")
	if rec.Code != 200 || rec.Header().Get("routing") != "" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
		t.Fatal("неверный ответ для роутера")
	}
	links := strings.Split(strings.TrimSpace(rec.Body.String()), "\n")
	if len(links) != 3 {
		t.Fatalf("ожидались 3 ссылки, получено %d", len(links))
	}
	names := map[string]bool{}
	for i, l := range links {
		u, err := url.Parse(l)
		if err != nil || u.Scheme != "vless" || u.User.Username() != "test-user" || u.Query().Get("pbk") != "key" || u.Query().Get("sid") != "ab" || u.Query().Get("flow") != "xtls-rprx-vision" || names[u.Fragment] || u.Fragment == "" || strings.HasPrefix(u.Fragment, "🛡") != (i == 2) {
			t.Fatalf("неверная ссылка %d", i)
		}
		names[u.Fragment] = true
	}
	if rec := get(t, h, "/sub/ok"); rec.Header().Get("routing") == "" || !strings.Contains(rec.Body.String(), "⚡ Авто") {
		t.Fatal("изменился исходный профиль")
	}
}
