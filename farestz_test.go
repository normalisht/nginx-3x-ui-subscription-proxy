package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestFarestzDomains(t *testing.T) {
	manual := routingProfile{
		DirectDomains:  []string{"domain:samokat.ru", "full:qr.nspk.ru"},
		FarestzExclude: []string{"nspk.ru", "shop.example.ru"},
	}
	body := []byte("# список\r\nDOMAIN-SUFFIX,News.RU\r\nDOMAIN-SUFFIX,news.ru\nDOMAIN-SUFFIX,api.news.ru\n" +
		"DOMAIN-SUFFIX,api.samokat.ru\nDOMAIN-SUFFIX,nspk.ru\nDOMAIN-SUFFIX,sbp.nspk.ru\n" +
		"DOMAIN-SUFFIX,example.ru\nDOMAIN-SUFFIX,notexample.ru\nDOMAIN-SUFFIX,co.uk\nDOMAIN-SUFFIX,github.io\n")
	got, err := manual.withFarestz(body)
	want := []string{"domain:samokat.ru", "full:qr.nspk.ru", "domain:news.ru", "domain:notexample.ru"}
	if err != nil || !slices.Equal(got.DirectDomains, want) || len(manual.DirectDomains) != 2 {
		t.Fatalf("объединение доменов: %v, ошибка %v", got.DirectDomains, err)
	}
	for name, bad := range map[string]string{
		"пусто": "", "ошибка сервера": "<html>", "маска": "DOMAIN-SUFFIX,*.ru",
		"корневая зона": "DOMAIN-SUFFIX,ru", "суффикс": "DOMAIN-SUFFIX,co.uk",
		"адрес": "DOMAIN-SUFFIX,1.2.3.4", "пустая метка": "DOMAIN-SUFFIX,foo..ru",
		"правило Xray": "DOMAIN-SUFFIX,regexp:.*", "постороннее поле": "DOMAIN-SUFFIX,a.ru,DIRECT",
		"обрыв": "DOMAIN-SUFFIX,ok.ru\nDOMAIN-SUFF", "слишком большой ответ": strings.Repeat(" ", maxFarestzSize+1) + "DOMAIN-SUFFIX,ok.ru",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := manual.withFarestz([]byte(bad)); err == nil {
				t.Fatal("некорректный список принят")
			}
		})
	}
}

func TestFarestzRefresh(t *testing.T) {
	s := newSource(t, http.StatusOK, simpleServer)
	other := newSource(t, http.StatusOK, simpleServer)
	c := routedConfig(t, "full|"+s.URL+" selective|"+other.URL)
	source := newSource(t, http.StatusOK, "DOMAIN-SUFFIX,news.ru\nDOMAIN-SUFFIX,sberbank.ru\nDOMAIN-SUFFIX,tbank.ru\nDOMAIN-SUFFIX,nspk.ru\nDOMAIN-SUFFIX,x5.ru\n")
	path := filepath.Join(t.TempDir(), "domains.list")
	f := newFetcher(testLog)
	list := &f.farestz
	list.client, list.url, list.cache = source.Client(), source.URL, path
	h := newHandler(c, f, testLog)
	check := func(want ...string) {
		t.Helper()
		var result []struct {
			Routing struct{ Rules []struct{ Domain []string } }
		}
		if err := json.Unmarshal(get(t, h, "/sub/id").Body.Bytes(), &result); err != nil || len(result) != 3 {
			t.Fatalf("подписка: %v", err)
		}
		rules := result[0].Routing.Rules
		if got := rules[len(rules)-3].Domain; !reflect.DeepEqual(got, slices.Concat(c.Profiles[0].DirectDomains, want)) {
			t.Fatalf("домены full: %v", got)
		}
		for _, rule := range result[1].Routing.Rules {
			if len(rule.Domain) != 0 {
				t.Fatal("в копию без правил попали домены")
			}
		}
		if !slices.Equal(result[2].Routing.Rules[2].Domain, c.Profiles[1].ProxyDomains) {
			t.Fatal("изменились домены selective")
		}
	}
	check()
	if !list.refresh(t.Context(), c.Profiles[0], testLog) {
		t.Fatal("нет обновления")
	}
	check("domain:news.ru")
	for _, status := range []int{200, 403, 502} {
		source.status, source.body = status, "DOMAIN-SUFFIX,bad.ru\nошибка"
		if list.refresh(t.Context(), c.Profiles[0], testLog) {
			t.Fatal("ошибочный ответ заменил список")
		}
		check("domain:news.ru")
	}
	f2 := newFetcher(testLog)
	f2.farestz.cache = path
	f2.farestz.restore(c.Profiles[0], testLog)
	h = newHandler(c, f2, testLog)
	check("domain:news.ru")
	source.status, source.body = http.StatusOK, "DOMAIN-SUFFIX,updated.ru"
	if !list.refresh(t.Context(), c.Profiles[0], testLog) {
		t.Fatal("нет повторного обновления")
	}
	h = newHandler(c, f, testLog)
	check("domain:updated.ru")
	if err := os.WriteFile(path, []byte("мусор"), 0600); err != nil {
		t.Fatal(err)
	}
	f3 := newFetcher(testLog)
	f3.farestz.cache = path
	f3.farestz.restore(c.Profiles[0], testLog)
	h = newHandler(c, f3, testLog)
	check()
}
