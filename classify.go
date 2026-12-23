package main

import (
	"errors"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

type Classified struct {
	Vendor    string
	Addresses []string
	Reason    string
}

var trailingCut = `.,;:)，。；）"'`
var storagePattern = regexp.MustCompile(`(?i)(?:oss|obs|tos)://[^\s<>"'，。；（）]+`)
var bucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,62}$`)
var objectPathPattern = regexp.MustCompile(`^[A-Za-z0-9._~%/-]*$`)

func ExtractAddresses(text string, patterns []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			continue
		}
		for _, v := range re.FindAllString(text, -1) {
			v = strings.TrimRight(v, trailingCut)
			if v != "" && !seen[v] {
				seen[v] = true
				out = append(out, v)
			}
		}
	}
	return out
}
func normalizeAddress(vendor, address string) (string, error) {
	if vendor == "haplox" {
		return normalizeRayfileAddress(address)
	}
	if address == "" || strings.IndexFunc(address, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return "", errors.New("address contains whitespace/control characters")
	}
	u, err := url.Parse(address)
	if err != nil {
		return "", err
	}
	expected := map[string]string{"novogene": "oss", "jiema": "oss", "xingyuan": "obs", "skyseq": "tos"}[vendor]
	if expected == "" || u.Scheme != expected || u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Port() != "" || !bucketPattern.MatchString(u.Host) {
		return "", fmt.Errorf("invalid %s storage URI", vendor)
	}
	if !objectPathPattern.MatchString(u.EscapedPath()) || strings.ContainsAny(u.Path, "\r\n\x00\\") {
		return "", errors.New("unsupported object path")
	}
	for _, part := range strings.Split(u.Path, "/") {
		if part == ".." || part == "." {
			return "", errors.New("unsafe object path")
		}
	}
	// Config values are data, never shell expressions. Decode validation prevents encoded traversal/control characters.
	if !objectPathPattern.MatchString(u.Path) {
		return "", errors.New("unsupported decoded object path")
	}
	return strings.TrimRight(address, "/"), nil
}
func mailEvidence(m *Mail) string {
	return html.UnescapeString(m.Subject + "\n" + m.BodyText + "\n" + htmlEvidence(m.BodyHTML))
}
func sourceAddresses(m *Mail) map[string]bool {
	out := map[string]bool{}
	evidence, _ := activeMailEvidence(m)
	for _, a := range ExtractAddresses(evidence, []string{storagePattern.String()}) {
		for _, v := range []string{"novogene", "xingyuan", "skyseq"} {
			if normalized, err := normalizeAddress(v, a); err == nil {
				out[normalized] = true
			}
		}
	}
	if rays, err := ExtractRayfileDownloads(evidence); err == nil {
		for _, r := range rays {
			out[r.Canonical] = true
		}
	}
	return out
}

func domainInList(domain string, list []string) bool {
	domain = strings.ToLower(strings.TrimSuffix(domain, "."))
	if domain == "" {
		return false
	}
	for _, allowed := range list {
		allowed = strings.ToLower(strings.TrimSuffix(allowed, "."))
		if domain == allowed || strings.HasSuffix(domain, "."+allowed) {
			return true
		}
	}
	return false
}

func senderAllowed(v *VendorCfg, domain string) bool {
	if len(v.SenderDomains) == 0 {
		return true
	}
	return domainInList(domain, v.SenderDomains)
}

func senderAllowedForMail(v *VendorCfg, senderDomain, origSenderDomain string) bool {
	if senderAllowed(v, senderDomain) {
		return true
	}
	if len(v.AllowForwardDomains) > 0 && domainInList(senderDomain, v.AllowForwardDomains) && origSenderDomain != "" {
		return senderAllowed(v, origSenderDomain)
	}
	return false
}

func bucketAllowed(v *VendorCfg, address string) bool {
	if len(v.BucketAllowlist) == 0 {
		return true
	}
	u, err := url.Parse(address)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Host)
	for _, b := range v.BucketAllowlist {
		if strings.ToLower(b) == host {
			return true
		}
	}
	return false
}

func hostAllowed(allowed []string, host string) bool {
	if len(allowed) == 0 {
		return true
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, a := range allowed {
		if strings.ToLower(strings.TrimSuffix(a, ".")) == host {
			return true
		}
	}
	return false
}

// Each vendor/address group is independent; mixed OSS/OBS/Rayfile mail is never resolved by map order.
func ClassifyAll(m *Mail, vendors map[string]*VendorCfg) ([]Classified, error) {
	evidence, origDomain := activeMailEvidence(m)
	grouped := map[string]map[string]bool{}
	add := func(vendor, addr string) {
		if grouped[vendor] == nil {
			grouped[vendor] = map[string]bool{}
		}
		grouped[vendor][addr] = true
	}

	// 1. OSS / OBS addresses.
	for _, a := range ExtractAddresses(evidence, []string{storagePattern.String()}) {
		lower := strings.ToLower(a)
		switch {
		case strings.HasPrefix(lower, "obs://"):
			norm, err := normalizeAddress("xingyuan", a)
			if err != nil {
				return nil, fmt.Errorf("malformed storage URI in email: %q", a)
			}
			v := vendors["xingyuan"]
			if v == nil || !v.Enabled {
				return nil, fmt.Errorf("delivery URI belongs to disabled vendor xingyuan")
			}
			if !senderAllowedForMail(v, m.SenderDomain, origDomain) {
				return nil, fmt.Errorf("sender domain is not allowed for xingyuan")
			}
			add("xingyuan", norm)
		case strings.HasPrefix(lower, "tos://"):
			norm, err := normalizeAddress("skyseq", a)
			if err != nil {
				return nil, fmt.Errorf("malformed storage URI in email: %q", a)
			}
			v := vendors["skyseq"]
			if v == nil || !v.Enabled {
				return nil, fmt.Errorf("delivery URI belongs to disabled vendor skyseq")
			}
			if !bucketAllowed(v, norm) {
				return nil, fmt.Errorf("TOS URI %q bucket is not in skyseq bucket_allowlist", norm)
			}
			if !senderAllowedForMail(v, m.SenderDomain, origDomain) {
				return nil, fmt.Errorf("sender domain is not allowed for skyseq")
			}
			add("skyseq", norm)
		case strings.HasPrefix(lower, "oss://"):
			norm, err := normalizeAddress("novogene", a)
			if err != nil {
				return nil, fmt.Errorf("malformed storage URI in email: %q", a)
			}
			var candidates []string
			for _, name := range []string{"novogene", "jiema"} {
				v := vendors[name]
				if v == nil || !v.Enabled {
					continue
				}
				if bucketAllowed(v, norm) && senderAllowedForMail(v, m.SenderDomain, origDomain) {
					candidates = append(candidates, name)
				}
			}
			if len(candidates) == 1 {
				add(candidates[0], norm)
				continue
			}
			if len(candidates) > 1 {
				return nil, fmt.Errorf("ambiguous OSS URI %q matches multiple enabled vendors %v; configure bucket_allowlist or sender_domains", norm, candidates)
			}
			// Distinguish disabled vs sender/bucket policy failure for clear diagnostics.
			anyEnabled := false
			for _, name := range []string{"novogene", "jiema"} {
				if v := vendors[name]; v != nil && v.Enabled {
					anyEnabled = true
					if !senderAllowedForMail(v, m.SenderDomain, origDomain) {
						return nil, fmt.Errorf("sender domain is not allowed for %s", name)
					}
				}
			}
			if !anyEnabled {
				return nil, fmt.Errorf("delivery URI belongs to disabled vendor novogene")
			}
			return nil, fmt.Errorf("OSS URI %q did not match any enabled vendor bucket/sender policy", norm)
		default:
			return nil, fmt.Errorf("malformed storage URI in email: %q", a)
		}
	}

	// 2. Haplox rayfile-c commands (only from active non-quoted mail body).
	if strings.Contains(evidence, "rayfile-c") {
		rays, err := ExtractRayfileDownloads(evidence)
		if err != nil {
			return nil, fmt.Errorf("malformed rayfile-c command in email: %w", err)
		}
		if len(rays) > 0 {
			v := vendors["haplox"]
			if v == nil || !v.Enabled {
				return nil, fmt.Errorf("delivery rayfile command belongs to disabled vendor haplox")
			}
			if !senderAllowedForMail(v, m.SenderDomain, origDomain) {
				return nil, fmt.Errorf("sender domain is not allowed for haplox")
			}
			for _, r := range rays {
				if !hostAllowed(v.Server.AllowedHosts, r.Host) {
					return nil, fmt.Errorf("rayfile host %q is not in haplox allowed_hosts", r.Host)
				}
				add("haplox", r.Canonical)
			}
		}
	}

	var names []string
	for name := range grouped {
		names = append(names, name)
	}
	sort.Strings(names)
	var groups []Classified
	for _, name := range names {
		var addresses []string
		for addr := range grouped[name] {
			addresses = append(addresses, addr)
		}
		sort.Strings(addresses)
		groups = append(groups, Classified{Vendor: name, Addresses: addresses, Reason: "regex: source URI and vendor scheme validated"})
	}
	// A recognizable but malformed delivery must remain retryable instead of being cached as irrelevant.
	if len(groups) == 0 && (len(storagePattern.FindAllString(evidence, -1)) > 0 || strings.Contains(evidence, "aliyuncs.com") || strings.Contains(evidence, "rayfile-c")) {
		return nil, errors.New("storage links exist but no enabled vendor has a valid matching URI")
	}
	return groups, nil
}
