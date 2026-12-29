package build

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Only reviewed, embedded files define commands. Neither the CLI nor a project
// can choose the base image, replace a script or enable a storage binding.
//
//go:embed plugins/*.json plugins/*.sh
var recipes embed.FS

type Plugin struct {
	ID                                         string
	Version                                    int
	Kind                                       string
	Requires                                   []string
	Builder, Dependencies, RuntimeImage, Entry string
	Start                                      []string
	Storage                                    bool
	Script, Revision                           string `json:"-"`
}

var images = map[string]string{
	"node":   NodeImage,
	"golang": "golang@sha256:4d2cf55d41880773be5cf6ad35fbdd53d3555d44e476a7892594482eac973bbe",
	"alpine": "alpine@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2",
}
var registry = loadPlugins()

func loadPlugins() map[string]Plugin {
	files, err := recipes.ReadDir("plugins")
	if err != nil {
		panic(err)
	}
	valid := regexp.MustCompile("^[a-z][a-z0-9-]{0,31}$")
	result := map[string]Plugin{}
	for _, file := range files {
		if !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		raw, err := recipes.ReadFile("plugins/" + file.Name())
		if err != nil {
			panic(err)
		}
		var p Plugin
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err = dec.Decode(&p); err != nil {
			panic(err)
		}
		script, err := recipes.ReadFile("plugins/" + p.ID + ".sh")
		p.Builder, p.RuntimeImage = images[p.Builder], images[p.RuntimeImage]
		if err != nil || !valid.MatchString(p.ID) || file.Name() != p.ID+".json" || p.Version < 1 || len(script) == 0 ||
			p.Builder == "" || p.RuntimeImage == "" || p.Entry == "" || len(p.Start) == 0 || len(p.Requires) == 0 ||
			!slices.Contains([]string{"static", "web"}, p.Kind) || !slices.Contains([]string{"none", "npm", "gomod"}, p.Dependencies) {
			panic("invalid internal build plugin " + file.Name())
		}
		p.Script = string(script)
		p.Revision = fmt.Sprintf("%x", sha256.Sum256([]byte(string(raw)+"\x00"+p.Builder+"\x00"+p.RuntimeImage+"\x00"+p.Script)))
		result[p.ID] = p
	}
	return result
}

func PluginFor(id string) (Plugin, bool) {
	p, ok := registry[id]
	p.Start = slices.Clone(p.Start)
	p.Requires = slices.Clone(p.Requires)
	return p, ok
}

// A worker advertises exactly the embedded plans it can execute. Jobs are
// pinned at registration so a rolling upgrade cannot silently change a build.
func Revisions() []string {
	var result []string
	for _, p := range registry {
		result = append(result, p.Revision)
	}
	slices.Sort(result)
	return result
}
