package domains

import (
	"errors"
	"os"
	"strings"

	"opencli/internal/conf"
	"opencli/internal/tenantfs"
)

// OpenLiteSpeed lists every website in one file, those of suspended ones are kept there as comments
const olsHeld = "#suspended "

// olsHold comments a domain's virtualhost block and listener maps out, or puts them back
func olsHold(text, domain string, off bool) (string, error) {
	lines := strings.Split(text, "\n")
	if !off {
		in := false
		for i, l := range lines {
			rest, held := strings.CutPrefix(l, olsHeld)
			if !held {
				in = false
				continue
			}
			if olsStarts(rest, domain) {
				in = true
			}
			if in || olsMaps(rest, domain) {
				lines[i] = rest
			}
			if in && strings.HasPrefix(rest, "}") {
				in = false
			}
		}
		return strings.Join(lines, "\n"), nil
	}
	depth := 0
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "#") && depth == 0 {
			continue
		}
		if depth > 0 || olsStarts(l, domain) {
			depth += olsBraces(l)
			lines[i] = olsHeld + l
		} else if olsMaps(l, domain) {
			lines[i] = olsHeld + l
		}
	}
	if depth != 0 {
		return text, errors.New("the virtualhost block of " + domain + " in openlitespeed.conf has no end")
	}
	return strings.Join(lines, "\n"), nil
}

// olsDrop deletes a domain's block and maps, commented out ones too. The container's start script would take a leftover for an existing website
func olsDrop(text, domain string) (string, error) {
	var out []string
	depth := 0
	gone := false
	for _, l := range strings.Split(text, "\n") {
		l2 := strings.TrimPrefix(l, olsHeld)
		if depth > 0 || olsStarts(l2, domain) {
			depth += olsBraces(l2)
			gone = depth == 0
			continue
		}
		if olsMaps(l2, domain) {
			continue
		}
		// the empty line that was after the block
		if gone && strings.TrimSpace(l) == "" {
			gone = false
			continue
		}
		gone = false
		out = append(out, l)
	}
	if depth != 0 {
		return text, errors.New("the virtualhost block of " + domain + " in openlitespeed.conf has no end")
	}
	return strings.Join(out, "\n"), nil
}

func olsStarts(l, domain string) bool {
	f := strings.Fields(strings.Replace(l, "{", " {", 1))
	return len(f) == 3 && strings.EqualFold(f[0], "virtualhost") && strings.EqualFold(f[1], domain) && f[2] == "{"
}

func olsMaps(l, domain string) bool {
	f := strings.Fields(l)
	return len(f) > 2 && f[0] == "map" && strings.EqualFold(f[1], domain)
}

// olsBraces counts only the ones that open or close a block, rewrite rules have their own
func olsBraces(l string) int {
	switch l = strings.TrimSpace(l); {
	case strings.HasPrefix(l, "#"):
	case l == "}":
		return -1
	case strings.HasSuffix(l, " {"), l == "{":
		return 1
	}
	return 0
}

func olsEdit(context string, change func(string) (string, error)) error {
	home := "/home/" + context
	b, err := tenantfs.Read(home, home+"/openlitespeed.conf")
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	text, err := change(string(b))
	if err != nil || text == string(b) {
		return err
	}
	// in place, the container mounts this one file
	return conf.WriteInPlaceOwned(home+"/openlitespeed.conf", text)
}

// ForgetOLS is for a deleted domain
func ForgetOLS(context, domain string) error {
	return olsEdit(context, func(s string) (string, error) { return olsDrop(s, domain) })
}
