package mcp

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The MCP Registry and the container registry read these values from the
// published files. A release must not ship while one of them disagrees.
//
// This is a consistency check of this repository. It does not replace the
// validation of the MCP Registry or a build of the image. The release
// workflow does both.
const (
	registryServerName = "io.github.kaizen-ai-systems/mcp-server"
	registryImage      = "ghcr.io/kaizen-ai-systems/mcp-server"
	registrySchemaURL  = "https://static.modelcontextprotocol.io/schemas/2025-12-11/server.schema.json"
	publicRepoURL      = "https://github.com/kaizen-ai-systems/mcp-server"
	hostedAPIBaseURL   = "https://api.kaizenaisystems.com"
)

// readModuleFile returns a file of the module with LF line ends. A checkout with
// core.autocrlf=true holds CRLF, which is not a difference of the file itself.
func readModuleFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return strings.ReplaceAll(string(data), "\r\n", "\n")
}

// readPlainModuleFile also refuses every byte that is not printable ASCII or LF,
// and so a CR that is not part of a CRLF.
func readPlainModuleFile(t *testing.T, name string) string {
	t.Helper()
	text := readModuleFile(t, name)
	for i := 0; i < len(text); i++ {
		if b := text[i]; b != '\n' && (b < 0x20 || b > 0x7e) {
			t.Fatalf("%s: byte %#x at offset %d; use printable ASCII and LF only", name, b, i)
		}
	}
	return text
}

// requirePrintableASCII walks a decoded JSON value. An escape such as \u2014 is
// ASCII in the file and not in the value that a client displays.
func requirePrintableASCII(t *testing.T, path string, value any) {
	t.Helper()
	switch v := value.(type) {
	case string:
		for _, r := range v {
			if r < 0x20 || r > 0x7e {
				t.Errorf("server.json %s holds %U; use printable ASCII only", path, r)
				return
			}
		}
	case []any:
		for _, item := range v {
			requirePrintableASCII(t, path+"[]", item)
		}
	case map[string]any:
		for key, item := range v {
			requirePrintableASCII(t, path+" key", key)
			requirePrintableASCII(t, path+"."+key, item)
		}
	}
}

// manifestMembers names the members of each object of server.json, first the
// required ones and then the optional ones.
var manifestMembers = map[string][2][]string{
	"$":                                   {{"$schema", "name", "title", "description", "version", "websiteUrl", "repository", "packages"}},
	"$.repository":                        {{"url", "source"}},
	"$.packages[]":                        {{"registryType", "identifier", "transport", "environmentVariables"}},
	"$.packages[].transport":              {{"type"}},
	"$.packages[].environmentVariables[]": {{"name", "description"}, {"isRequired", "isSecret", "default"}},
}

// manifestProblems reads server.json token by token, because a Go struct hides
// what the release depends on. It takes a member in another case, and the last of
// two equal members. The MCP Registry also drops an optional member that holds
// false, null, "", [] or {}. Its record would then differ from server.json, and
// the release workflow would refuse the record that it just published.
func manifestProblems(raw string) ([]string, error) {
	var problems []string
	report := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	decoder := json.NewDecoder(strings.NewReader(raw))
	var walk func(path string) error
	walk = func(path string) error {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		switch token {
		case json.Delim('{'):
			members, seen := manifestMembers[path], map[string]bool{}
			for decoder.More() {
				token, err := decoder.Token()
				if err != nil {
					return err
				}
				key := fmt.Sprint(token)
				if seen[key] {
					report("%s has the member %q twice", path, key)
				}
				seen[key] = true
				if !slices.Contains(members[0], key) && !slices.Contains(members[1], key) {
					report("%s has the member %q, which is not expected", path, key)
				}
				if err := walk(path + "." + key); err != nil {
					return err
				}
			}
			for _, key := range members[0] {
				if !seen[key] {
					report("%s lacks the member %q", path, key)
				}
			}
			if len(seen) == 0 {
				report("%s is an empty object", path)
			}
			_, err = decoder.Token() // the closing brace
		case json.Delim('['):
			if !decoder.More() {
				report("%s is an empty list", path)
			}
			for decoder.More() {
				if err := walk(path + "[]"); err != nil {
					return err
				}
			}
			_, err = decoder.Token() // the closing bracket
		case nil, false, "":
			report("%s is %#v; leave the member out", path, token)
		}
		return err
	}
	err := walk("$")
	return problems, err
}

// TestManifestProblems changes server.json in memory. Each change is one that the
// struct of TestRegistryManifestMatchesServer accepts or reads as a missing member.
func TestManifestProblems(t *testing.T) {
	raw := readPlainModuleFile(t, "server.json")
	const secret, version, url = `"isSecret": true`, `"version": "`, `"name": "KAIZEN_API_BASE_URL",`
	for _, tc := range []struct{ old, new, want string }{
		{url, url + ` "isRequired": false,`, `$.packages[].environmentVariables[].isRequired is false`},
		{url, url + ` "isSecret": null,`, `$.packages[].environmentVariables[].isSecret is <nil>`},
		{url, url + ` "default": "",`, `$.packages[].environmentVariables[].default is ""`},
		{url, url + ` "choices": [],`, `$.packages[].environmentVariables[].choices is an empty list`},
		{url, url + ` "variables": {},`, `$.packages[].environmentVariables[].variables is an empty object`},
		{version, `"version": "0.0.0", ` + version, `$ has the member "version" twice`},
		{secret, secret + `, ` + secret, `$.packages[].environmentVariables[] has the member "isSecret" twice`},
		{version, `"Version": "`, `$ has the member "Version", which is not expected`},
		{version, `"Version": "`, `$ lacks the member "version"`},
		{secret, `"IsSecret": true`, `$.packages[].environmentVariables[] has the member "IsSecret", which is not expected`},
	} {
		if strings.Count(raw, tc.old) != 1 {
			t.Fatalf("server.json holds %s %d times, want once", tc.old, strings.Count(raw, tc.old))
		}
		problems, err := manifestProblems(strings.Replace(raw, tc.old, tc.new, 1))
		if err != nil {
			t.Errorf("%s: %v", tc.new, err)
		}
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.HasPrefix(p, tc.want) }) {
			t.Errorf("%s: got %q, want %q", tc.new, problems, tc.want)
		}
	}
}

func TestRegistryManifestMatchesServer(t *testing.T) {
	type input struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		IsRequired  bool   `json:"isRequired"`
		IsSecret    bool   `json:"isSecret"`
		Default     string `json:"default"`
	}
	var manifest struct {
		Schema      string `json:"$schema"`
		Name        string `json:"name"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Version     string `json:"version"`
		WebsiteURL  string `json:"websiteUrl"`
		Repository  struct {
			URL    string `json:"url"`
			Source string `json:"source"`
		} `json:"repository"`
		Packages []struct {
			RegistryType string `json:"registryType"`
			Identifier   string `json:"identifier"`
			Transport    struct {
				Type string `json:"type"`
			} `json:"transport"`
			EnvironmentVariables []input `json:"environmentVariables"`
		} `json:"packages"`
	}
	raw := readPlainModuleFile(t, "server.json")
	// The registry refuses an OCI package that has version, registryBaseUrl or
	// fileSha256. This decoder refuses those and every other member that the
	// checks below do not cover.
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		t.Fatalf("server.json: %v", err)
	}
	if _, err := decoder.Token(); err != io.EOF {
		t.Fatalf("server.json: unexpected data after the document (%v)", err)
	}
	var decoded any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("server.json: %v", err)
	}
	requirePrintableASCII(t, "$", decoded)
	problems, err := manifestProblems(raw)
	if err != nil {
		t.Fatalf("server.json: %v", err)
	}
	for _, problem := range problems {
		t.Errorf("server.json: %s", problem)
	}

	for field, pair := range map[string][2]string{
		"$schema":           {manifest.Schema, registrySchemaURL},
		"name":              {manifest.Name, registryServerName},
		"version":           {manifest.Version, serverVersion},
		"websiteUrl":        {manifest.WebsiteURL, "https://www.kaizenaisystems.com"},
		"repository.url":    {manifest.Repository.URL, publicRepoURL},
		"repository.source": {manifest.Repository.Source, "github"},
	} {
		if pair[0] != pair[1] {
			t.Errorf("server.json %s = %q, want %q", field, pair[0], pair[1])
		}
	}
	// Limits of the 2025-12-11 schema. The values are ASCII, so bytes are characters.
	for field, value := range map[string]string{"title": manifest.Title, "description": manifest.Description} {
		if strings.TrimSpace(value) == "" || len(value) > 100 {
			t.Errorf("server.json %s has %d characters, want 1 to 100", field, len(value))
		}
	}

	if len(manifest.Packages) != 1 {
		t.Fatalf("server.json has %d packages, want 1", len(manifest.Packages))
	}
	pkg := manifest.Packages[0]
	if pkg.RegistryType != "oci" || pkg.Transport.Type != "stdio" {
		t.Errorf("package is %q over %q, want oci over stdio", pkg.RegistryType, pkg.Transport.Type)
	}
	if want := registryImage + ":" + serverVersion; pkg.Identifier != want {
		t.Errorf("package identifier = %q, want %q", pkg.Identifier, want)
	}
	// Each variable is found by its name. The order in the file does not matter.
	want := map[string]input{
		"KAIZEN_API_KEY":      {Name: "KAIZEN_API_KEY", IsRequired: true, IsSecret: true},
		"KAIZEN_API_BASE_URL": {Name: "KAIZEN_API_BASE_URL", Default: hostedAPIBaseURL},
	}
	seen := map[string]bool{}
	for _, got := range pkg.EnvironmentVariables {
		expected, known := want[got.Name]
		switch {
		case !known:
			t.Errorf("environment variable %q is not expected", got.Name)
			continue
		case seen[got.Name]:
			t.Errorf("environment variable %q is declared twice", got.Name)
			continue
		}
		seen[got.Name] = true
		if strings.TrimSpace(got.Description) == "" {
			t.Errorf("environment variable %q needs a description", got.Name)
		}
		got.Description = ""
		if got != expected {
			t.Errorf("environment variable %q = %+v, want %+v", got.Name, got, expected)
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("environment variable %q is missing", name)
		}
	}
}

// dockerInstructions returns the instructions of each stage. Comments and empty
// lines are dropped, a line that ends with a backslash is joined with the next
// one, and runs of spaces become one space.
func dockerInstructions(t *testing.T, dockerfile string) [][]string {
	t.Helper()
	var stages [][]string
	pending := ""
	for _, line := range strings.Split(dockerfile, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasSuffix(trimmed, "\\") {
			pending += strings.TrimSuffix(trimmed, "\\") + " "
			continue
		}
		instruction := strings.Join(strings.Fields(pending+trimmed), " ")
		pending = ""
		if strings.HasPrefix(strings.ToUpper(instruction), "FROM ") {
			stages = append(stages, nil)
		}
		if len(stages) == 0 {
			t.Fatalf("Dockerfile: %q comes before the first FROM", instruction)
		}
		stages[len(stages)-1] = append(stages[len(stages)-1], instruction)
	}
	if pending != "" {
		t.Fatalf("Dockerfile ends inside a continued line")
	}
	return stages
}

func TestContainerImageDefinition(t *testing.T) {
	stages := dockerInstructions(t, readPlainModuleFile(t, "Dockerfile"))
	if len(stages) != 2 {
		t.Fatalf("Dockerfile has %d stages, want a build stage and a runtime stage", len(stages))
	}
	// Each stage is compared instruction by instruction. An entry that starts
	// with ^ is a pattern, so a new pin or a new label text needs no edit here.
	// Every base image is a tag pinned by digest.
	quote := regexp.QuoteMeta
	wantStages := [][]string{
		{
			`^FROM --platform=\$BUILDPLATFORM golang:[0-9]+\.[0-9]+\.[0-9]+-alpine@sha256:[0-9a-f]{64} AS build$`,
			`ARG TARGETARCH`,
			`WORKDIR /src`,
			`COPY go.mod main.go LICENSE ./`,
			`COPY internal/mcp/ ./internal/mcp/`,
			`RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} GOPROXY=off GOFLAGS=-buildvcs=false go build -trimpath -ldflags="-s -w" -o /mcp-server .`,
		},
		{
			`^FROM gcr\.io/distroless/static-debian12:nonroot@sha256:[0-9a-f]{64}$`,
			`LABEL io.modelcontextprotocol.server.name="` + registryServerName + `"`,
			`^LABEL org\.opencontainers\.image\.title="[^"]+"$`,
			`^LABEL org\.opencontainers\.image\.description="[^"]+"$`,
			`LABEL org.opencontainers.image.source="` + publicRepoURL + `"`,
			`LABEL org.opencontainers.image.licenses="MIT"`,
			`ENV KAIZEN_API_BASE_URL=` + hostedAPIBaseURL,
			`COPY --from=build /src/LICENSE /licenses/LICENSE`,
			`COPY --from=build /usr/local/go/LICENSE /licenses/go.LICENSE`,
			`COPY --from=build /mcp-server /mcp-server`,
			`USER 65532:65532`,
			`ENTRYPOINT ["/mcp-server"]`,
		},
	}
	for s, want := range wantStages {
		got := stages[s]
		for i := 0; i < len(got) || i < len(want); i++ {
			switch {
			case i >= len(got):
				t.Errorf("Dockerfile stage %d lacks the instruction: %s", s+1, want[i])
			case i >= len(want):
				t.Errorf("Dockerfile stage %d has an instruction that is not expected: %s", s+1, got[i])
			default:
				pattern := want[i]
				if !strings.HasPrefix(pattern, "^") {
					pattern = "^" + quote(pattern) + "$"
				}
				if !regexp.MustCompile(pattern).MatchString(got[i]) {
					t.Errorf("Dockerfile stage %d instruction %d = %q, want %s", s+1, i+1, got[i], want[i])
				}
			}
		}
	}

	// The build context is an allow list, so nothing else can reach the builder.
	wantIgnore := []string{"**", "!go.mod", "!main.go", "!LICENSE", "!internal/mcp/*.go", "internal/mcp/*_test.go"}
	var ignore []string
	for _, line := range strings.Split(readPlainModuleFile(t, ".dockerignore"), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			ignore = append(ignore, line)
		}
	}
	if !slices.Equal(ignore, wantIgnore) {
		t.Errorf(".dockerignore = %q, want %q", ignore, wantIgnore)
	}
}

func TestReadmeNamesTheReleasedImage(t *testing.T) {
	image := registryImage + ":" + serverVersion
	var lines []string
	for _, line := range strings.Split(readModuleFile(t, "README.md"), "\n") {
		lines = append(lines, strings.TrimSpace(line))
	}
	// Each example is one complete line of the README.
	for _, example := range []string{
		`docker run -i --rm -e KAIZEN_API_KEY ` + image,
		`"args": ["run", "-i", "--rm", "-e", "KAIZEN_API_KEY", "` + image + `"],`,
		`gh attestation verify oci://` + image + ` --repo kaizen-ai-systems/mcp-server`,
	} {
		count := 0
		for _, line := range lines {
			if line == example {
				count++
			}
		}
		if count != 1 {
			t.Errorf("README.md has the line %q %d times, want once", example, count)
		}
	}
	// Every other mention with a tag or a digest must be the same complete
	// reference. A longer tag such as 0.27.10 is a different reference.
	reference := regexp.MustCompile(regexp.QuoteMeta(registryImage) + `[:@][^\s"'` + "`" + `<>)\]]*`)
	found := reference.FindAllString(strings.Join(lines, "\n"), -1)
	if len(found) < 3 {
		t.Errorf("README.md names the image with a tag %d times, want at least 3", len(found))
	}
	for _, got := range found {
		if got != image {
			t.Errorf("README.md names %q, want %q", got, image)
		}
	}
}
