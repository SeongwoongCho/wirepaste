package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var hostPort = regexp.MustCompile(`^([^:]+|.*\[[^\]]+\]):(\d+)$`)

// address is the opposite of parseAddress.
func (t Target) address() string {
	s := ""
	if t.Port != 0 {
		s += "-p " + strconv.Itoa(t.Port) + " "
	}
	if t.Key != "" {
		s += `-i "` + t.Key + `" `
	}
	if t.Jump != "" {
		s += "-J " + t.Jump + " "
	}
	return s + t.Host
}

// parseAddress understands what people type after ssh, including "ssh" itself: -p, -i, -l, -J, host:port and
// ssh:// addresses. Options that do not matter for a second connection are dropped.
func parseAddress(text string) (t Target, problem string) {
	words := splitWords(text)
	if len(words) > 0 && (words[0] == "ssh" || words[0] == "ssh.exe") {
		words = words[1:]
	}
	login := ""
	for i := 0; i < len(words); i++ {
		w := words[i]
		if len(w) < 2 || w[0] != '-' {
			if t.Host != "" {
				break // the command to run there
			}
			t.Host = w
			continue
		}
		const flags, withValue = "46AaCfGgKkMNnqsTtVvXxYy", "BbcDEeFIiJLlmOopQRSWw"
		for w = w[1:]; w != "" && strings.ContainsRune(flags, rune(w[0])); {
			w = w[1:]
		}
		if w == "" {
			continue
		}
		option, value := w[:1], w[1:]
		if !strings.Contains(withValue, option) {
			return t, "-" + option
		}
		if value == "" {
			if i++; i >= len(words) {
				return t, "-" + option
			}
			value = words[i]
		}
		switch option {
		case "p":
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 || n > 65535 {
				return t, "-p " + value
			}
			t.Port = n
		case "i":
			if t.Key = findKey(value); t.Key == "" {
				return t, "-i " + value
			}
		case "l":
			login = value
		case "J":
			t.Jump = value
		case "D", "E", "e", "L", "m", "R", "w": // forwardings and the like
		default:
			return t, "-" + option + " " + value
		}
	}
	if rest, ok := strings.CutPrefix(t.Host, "ssh://"); ok {
		t.Host = strings.TrimSuffix(rest, "/")
	}
	if m := hostPort.FindStringSubmatch(t.Host); m != nil {
		t.Host = m[1]
		if n, _ := strconv.Atoi(m[2]); t.Port == 0 {
			t.Port = n
		}
	}
	t.Host = strings.NewReplacer("[", "", "]", "").Replace(t.Host)
	if login != "" && !strings.Contains(t.Host, "@") {
		t.Host = login + "@" + t.Host
	}
	if !t.valid() {
		return t, text
	}
	return t, ""
}

// splitWords splits at spaces outside quotes. A backslash is an ordinary character: Windows paths have them.
func splitWords(s string) (words []string) {
	var word strings.Builder
	var quoted rune
	started := false
	for _, r := range s {
		switch {
		case quoted != 0 && r == quoted:
			quoted = 0
		case quoted != 0:
			word.WriteRune(r)
		case r == '"' || r == '\'':
			quoted, started = r, true
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			if started {
				words = append(words, word.String())
				word.Reset()
			}
			started = false
		default:
			word.WriteRune(r)
			started = true
		}
	}
	if started {
		words = append(words, word.String())
	}
	return words
}

// findKey looks for a key file the way the user may have named it; the folder of their terminal is unknown here.
func findKey(p string) string {
	if rest, ok := strings.CutPrefix(p, "~"); ok {
		p = filepath.Join(homeDir(), rest)
	}
	places := []string{p}
	if !filepath.IsAbs(p) {
		places = []string{filepath.Join(homeDir(), p), filepath.Join(sshDir(), p), filepath.Join(homeDir(), "Downloads", p)}
	}
	for _, f := range places {
		if st, err := os.Stat(f); err == nil && !st.IsDir() {
			return f
		}
	}
	return ""
}

// sshHosts lists the names in the user's ssh config, for the server field.
func sshHosts() []string {
	seen := map[string]bool{}
	hosts := []string{}
	var read func(file string, depth int)
	read = func(file string, depth int) {
		data, err := os.ReadFile(file)
		if err != nil || depth > 4 {
			return
		}
		for _, line := range strings.Split(string(data), "\n") {
			f := strings.Fields(strings.Replace(line, "=", " ", 1))
			if len(f) < 2 {
				continue
			}
			switch strings.ToLower(f[0]) {
			case "host":
				for _, h := range f[1:] {
					if okHost.MatchString(h) && !seen[h] {
						seen[h] = true
						hosts = append(hosts, h)
					}
				}
			case "include":
				for _, p := range f[1:] {
					if rest, ok := strings.CutPrefix(p, "~/"); ok {
						p = filepath.Join(homeDir(), rest)
					} else if !filepath.IsAbs(p) {
						p = filepath.Join(sshDir(), p)
					}
					files, _ := filepath.Glob(p)
					for _, f := range files {
						read(f, depth+1)
					}
				}
			}
		}
	}
	read(filepath.Join(sshDir(), "config"), 0)
	return hosts
}
