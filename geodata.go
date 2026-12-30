package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"regexp"
	"slices"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"
)

type podkopRule struct {
	Domain  []string `json:"domain,omitempty"`
	Suffix  []string `json:"domain_suffix,omitempty"`
	Keyword []string `json:"domain_keyword,omitempty"`
	Regex   []string `json:"domain_regex,omitempty"`
	CIDR    []string `json:"ip_cidr,omitempty"`
}

var errGeodata = errors.New("неверный формат геобазы")

// В GeoIP и GeoSite одинаковая оболочка protobuf. Разбираем только нужные группы,
// чтобы не держать в памяти миллионы записей полной базы.
func geoFields(b []byte, visit func(protowire.Number, []byte, uint64) error) error {
	for len(b) > 0 {
		number, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return errGeodata
		}
		b = b[n:]
		var raw []byte
		var value uint64
		switch typ {
		case protowire.BytesType:
			raw, n = protowire.ConsumeBytes(b)
		case protowire.VarintType:
			value, n = protowire.ConsumeVarint(b)
		default:
			return errGeodata
		}
		if n < 0 {
			return errGeodata
		}
		if err := visit(number, raw, value); err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}

func (r *podkopRule) addDomain(kind uint64, value string) error {
	if value == "" {
		return errGeodata
	}
	switch kind {
	case 0:
		r.Keyword = append(r.Keyword, value)
	case 1:
		if _, err := regexp.Compile(value); err != nil {
			return errGeodata
		}
		r.Regex = append(r.Regex, value)
	case 2:
		r.Suffix = append(r.Suffix, value)
	case 3:
		r.Domain = append(r.Domain, value)
	default:
		return errGeodata
	}
	return nil
}

func (r *podkopRule) addRecord(item []byte, ip bool) error {
	var value []byte
	var code uint64
	err := geoFields(item, func(field protowire.Number, raw []byte, n uint64) error {
		if (ip && field == 1) || (!ip && field == 2) {
			value = raw
		}
		if (ip && field == 2) || (!ip && field == 1) {
			code = n
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !ip {
		return r.addDomain(code, string(value))
	}
	addr, ok := netip.AddrFromSlice(value)
	if !ok || code > uint64(addr.BitLen()) || code == 0 {
		return errGeodata
	}
	// В Podkop 0.7 набор nftables для внешних подсетей имеет тип ipv4_addr.
	if addr.Is4() {
		r.CIDR = append(r.CIDR, netip.PrefixFrom(addr, int(code)).Masked().String())
	}
	return nil
}

func parseGeodata(data io.Reader, rules []string, ip bool) (podkopRule, error) {
	var r podkopRule
	wanted := map[string]bool{}
	for _, rule := range rules {
		kind, value, _ := strings.Cut(rule, ":")
		switch {
		case ip && kind == "geoip", !ip && kind == "geosite":
			wanted[strings.ToLower(value)] = true
		case ip:
			prefix, err := netip.ParsePrefix(rule)
			if err != nil {
				addr, e := netip.ParseAddr(rule)
				if e != nil {
					return r, errGeodata
				}
				prefix = netip.PrefixFrom(addr, addr.BitLen())
			}
			if prefix.Addr().Is4() {
				r.CIDR = append(r.CIDR, prefix.Masked().String())
			}
		default:
			idx := slices.Index([]string{"keyword", "regexp", "domain", "full"}, kind)
			if idx < 0 {
				return r, fmt.Errorf("неподдерживаемый тип домена %q", kind)
			}
			if err := r.addDomain(uint64(idx), value); err != nil {
				return r, err
			}
		}
	}
	if len(wanted) > 0 {
		if err := r.readGroups(data, wanted, ip); err != nil {
			return r, err
		}
	}
	for key := range wanted {
		return r, fmt.Errorf("в геобазе отсутствует группа %s", key)
	}
	for _, list := range []*[]string{&r.Domain, &r.Suffix, &r.Keyword, &r.Regex, &r.CIDR} {
		slices.Sort(*list)
		*list = slices.Compact(*list)
	}
	return r, nil
}

func readGeoBlock(b *bufio.Reader) (int, error) {
	tag, err := b.ReadByte()
	if err != nil {
		return 0, err
	}
	if tag != 0x0a {
		return 0, errGeodata
	}
	size, err := binary.ReadUvarint(b)
	if err != nil || size == 0 || size > 160<<20 {
		return 0, errGeodata
	}
	return int(size), nil
}

func (r *podkopRule) readGroups(data io.Reader, wanted map[string]bool, ip bool) error {
	limited := &io.LimitedReader{R: data, N: 160 << 20}
	b := bufio.NewReader(limited)
	for {
		size, err := readGeoBlock(b)
		if err == io.EOF && limited.N > 0 {
			return nil
		}
		if err != nil {
			return errGeodata
		}
		// В Runet Freedom первым полем группы идёт код. Пропускаем ненужные группы без выделения памяти под них.
		group := &io.LimitedReader{R: b, N: int64(size)}
		head := bufio.NewReader(group)
		n, err := readGeoBlock(head)
		if err != nil || n > 255 {
			return errGeodata
		}
		name := make([]byte, n)
		if _, err := io.ReadFull(head, name); err != nil {
			return errGeodata
		}
		key := strings.ToLower(string(name))
		if !wanted[key] {
			if _, err := io.Copy(io.Discard, head); err != nil || group.N != 0 {
				return errGeodata
			}
			continue
		}
		left := group.N + int64(head.Buffered())
		if left > 16<<20 {
			return errGeodata
		}
		records := make([]byte, left)
		if _, err := io.ReadFull(head, records); err != nil {
			return errGeodata
		}
		err = geoFields(records, func(k protowire.Number, item []byte, v uint64) error {
			if ip && k == 3 && v != 0 {
				return errGeodata
			}
			if k == 2 {
				if err := r.addRecord(item, ip); err != nil {
					return err
				}
				delete(wanted, key)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
}
