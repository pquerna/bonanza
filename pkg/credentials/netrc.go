package credentials

import (
	"encoding/base64"
	"net/http"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ParseNetrc parses the contents of a .netrc file, returning the HTTP
// headers needed to authenticate against each host it lists, using
// HTTP basic authentication with the login and password of the host.
//
// The "default" entry is ignored, as credentials are only handed out
// for hosts that are listed explicitly. Macro definitions are skipped.
func ParseNetrc(data []byte) (map[string]http.Header, error) {
	type entry struct {
		login, password string
	}
	entries := map[string]*entry{}
	var current *entry

	var tokens []string
	inMacro := false
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if inMacro {
			// Macro definitions end at the first empty line.
			if line == "" {
				inMacro = false
			}
			continue
		}
		fields := strings.Fields(line)
		if i := slices.Index(fields, "macdef"); i >= 0 {
			fields = fields[:i]
			inMacro = true
		}
		tokens = append(tokens, fields...)
	}

	for i := 0; i < len(tokens); i++ {
		switch tokens[i] {
		case "machine":
			if i+1 >= len(tokens) {
				return nil, status.Error(codes.InvalidArgument, "Keyword \"machine\" is not followed by a host name")
			}
			i++
			current = &entry{}
			entries[tokens[i]] = current
		case "default":
			// Credentials of the default entry are ignored.
			current = nil
		case "login", "password", "account":
			if i+1 >= len(tokens) {
				return nil, status.Errorf(codes.InvalidArgument, "Keyword %#v is not followed by a value", tokens[i])
			}
			i++
			if current != nil {
				switch tokens[i-1] {
				case "login":
					current.login = tokens[i]
				case "password":
					current.password = tokens[i]
				}
			}
		default:
			return nil, status.Errorf(codes.InvalidArgument, "Unknown keyword %#v", tokens[i])
		}
	}

	headers := make(map[string]http.Header, len(entries))
	for host, e := range entries {
		if e.login == "" && e.password == "" {
			continue
		}
		headers[host] = http.Header{
			"Authorization": []string{"Basic " + base64.StdEncoding.EncodeToString([]byte(e.login+":"+e.password))},
		}
	}
	return headers, nil
}
