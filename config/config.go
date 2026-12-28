// Package config loads the files the operator mounts (api/runtime/v1) and
// the metadata of the prepared game.
package config

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"
)

type Paths struct {
	Config string
	Access string
	// AccessNamed: the environment names the access file, as Operator does.
	// It must exist then: without its lists, the server would be open.
	AccessNamed bool
	Data        string
	AgentToken  string
	JobRequest  string
	Termination string
	RuntimeInfo string
}

// Overrides outside the operator contract. Custom images use
// QUMINE_RUNTIME_INFO, read only when QUMINE_RUNTIME is empty.
const (
	envJobRequest     = "QUMINE_JOB_REQUEST"
	envTerminationLog = "QUMINE_TERMINATION_LOG"
	envRuntimeInfo    = "QUMINE_RUNTIME_INFO"

	defaultTerminationLog = "/dev/termination-log"
	defaultRuntimeInfo    = "/opt/qumine/runtime.json"
)

func PathsFromEnv() Paths {
	return Paths{
		Config:      cmp.Or(os.Getenv(runtimev1.EnvConfig), runtimev1.ConfigPath),
		Access:      cmp.Or(os.Getenv(runtimev1.EnvAccess), runtimev1.AccessPath),
		AccessNamed: os.Getenv(runtimev1.EnvAccess) != "",
		Data:        cmp.Or(os.Getenv(runtimev1.EnvData), runtimev1.DataPath),
		AgentToken:  cmp.Or(os.Getenv(runtimev1.EnvAgentTokenFile), runtimev1.AgentTokenPath),
		JobRequest:  cmp.Or(os.Getenv(envJobRequest), runtimev1.JobDir+"/"+agentv1.JobRequestFile),
		Termination: cmp.Or(os.Getenv(envTerminationLog), defaultTerminationLog),
		RuntimeInfo: cmp.Or(os.Getenv(envRuntimeInfo), defaultRuntimeInfo),
	}
}

// RuntimeInfo describes a prepared installation and its launch files.
type RuntimeInfo struct {
	Type        runtimev1.SoftwareType `json:"type"`
	Version     string                 `json:"version"`
	Build       string                 `json:"build,omitempty"` // of a distribution that is not a mod loader
	JavaMajor   int                    `json:"javaMajor"`
	DataVersion int32                  `json:"dataVersion"`
	ServerJar   string                 `json:"serverJar,omitempty"`
	Log4jConfig string                 `json:"log4jConfig,omitempty"`
	// BundlerRepoDir holds the server jar's extracted libraries.
	BundlerRepoDir string `json:"bundlerRepoDir,omitempty"`
	// LoaderVersion is the mod loader version of a Fabric, Quilt, Forge or NeoForge
	// installation, such as "0.16.10" or "21.1.77".
	LoaderVersion string `json:"loaderVersion,omitempty"`
	// ArgFile is an absolute Java @argfile that starts a mod loader. When
	// set, the server starts with "@<ArgFile> nogui" instead of
	// "-jar <ServerJar> nogui".
	ArgFile string `json:"argFile,omitempty"`
	// WorkingLib is a directory whose files the server expects in lib/ below
	// its working directory.
	WorkingLib string `json:"workingLib,omitempty"`
}

func LoadRuntimeInfo(path string) (*RuntimeInfo, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading runtime info: %w", err)
	}
	var ri RuntimeInfo
	if err := json.Unmarshal(data, &ri); err != nil {
		return nil, fmt.Errorf("parsing runtime info %s: %w", path, err)
	}
	if ri.ServerJar == "" {
		return nil, fmt.Errorf("runtime info %s names no server jar", path)
	}
	return &ri, nil
}

// LoadConfig reads and validates the configuration. Unknown fields, such
// as the operator's pod settings, are ignored.
func LoadConfig(path string) (*runtimev1.Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config: %w", err)
	}
	var cfg runtimev1.Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing config %s: %w", path, err)
	}
	// An explicit server-public-ip property takes precedence over a
	// load balancer address discovered by the operator.
	if ip := os.Getenv(runtimev1.EnvBedrockPublicIP); ip != "" && cfg.Server.Software.Type == runtimev1.SoftwareBedrock {
		props := cfg.Server.Properties
		i := slices.IndexFunc(props, func(p runtimev1.Property) bool { return p.Name == "server-public-ip" })
		if i < 0 {
			cfg.Server.Properties = append(cfg.Server.Properties, runtimev1.Property{Name: "server-public-ip", Value: ip})
		} else if props[i].Value == "" {
			props[i].Value = ip
		}
	}
	if err := Validate(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// LoadAccess reads the access file. A missing file means no entries.
func LoadAccess(path string) (*runtimev1.Access, []byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &runtimev1.Access{}, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("reading access: %w", err)
	}
	a, err := ParseAccess(data)
	return a, data, err
}

func ParseAccess(data []byte) (*runtimev1.Access, error) {
	var a runtimev1.Access
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &a); err != nil {
			return nil, fmt.Errorf("parsing access: %w", err)
		}
	}
	if err := validateAccess(&a); err != nil {
		return nil, err
	}
	return &a, nil
}
