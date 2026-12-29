// Package brand owns the product-prefix configuration of the nib substrate.
//
// Every nib package that names a Dapr component, a PubSub topic, an environment
// variable, a plan artifact, an MCP tool or a container mount root must take the
// prefix from a Config value instead of hard-coding the "sofa" product name. The
// substrate therefore stays reusable while sofa keeps its historical wire
// surface byte-for-byte, because DefaultSofa reproduces the literals that the
// current code base already emits.
package brand

import "strings"

// Config is the frozen product-prefix table shared by the nib substrate packages.
//
// Each field is a pure string prefix or name. Zero values are never meaningful:
// call WithDefaults (or DefaultSofa) before handing a Config to a nib package.
type Config struct {
	// AppName is the bare product name used for Dapr app IDs and CLI naming
	// (e.g. "sofa").
	AppName string
	// PubSubName is the Dapr PubSub component name (e.g. "sofa-pubsub").
	PubSubName string
	// EventTopicPrefix is the leading segment of every PubSub topic
	// (e.g. "sofa", yielding "sofa.run.events").
	EventTopicPrefix string
	// EnvVarPrefix is the environment variable prefix for HCL input variables
	// (e.g. "SOFA_VAR_").
	EnvVarPrefix string
	// PlanExtension is the plan artifact file extension (e.g. ".sofaplan").
	PlanExtension string
	// ToolPrefix is the MCP tool name prefix (e.g. "sofa_").
	ToolPrefix string
	// ContainerRootDir is the absolute mount root of the control-plane state
	// directory inside a sandbox container (e.g. "/.sofa").
	ContainerRootDir string
}

// DefaultSofa returns the sofa product-prefix defaults.
//
// The literals below are the ones sofa already emits today; changing any of them
// is a wire-compatibility change, not a rename.
func DefaultSofa() Config {
	return Config{
		AppName:          "sofa",
		PubSubName:       "sofa-pubsub",
		EventTopicPrefix: "sofa",
		EnvVarPrefix:     "SOFA_VAR_",
		PlanExtension:    ".sofaplan",
		ToolPrefix:       "sofa_",
		ContainerRootDir: "/.sofa",
	}
}

// DefaultNib returns the nib product-prefix defaults for a standalone nib
// deployment that carries no sofa domain naming.
func DefaultNib() Config {
	return Config{
		AppName:          "nib",
		PubSubName:       "nib-pubsub",
		EventTopicPrefix: "nib",
		EnvVarPrefix:     "NIB_VAR_",
		PlanExtension:    ".nibplan",
		ToolPrefix:       "nib_",
		ContainerRootDir: "/.nib",
	}
}

// WorkerEventsTopic returns the PubSub topic worker lifecycle events are
// published to. The event topic prefix is trimmed and defaulted first, so a
// zero Config yields the neutral nib topic while DefaultSofa yields the
// historical sofa topic.
func (c Config) WorkerEventsTopic() string {
	return strings.TrimSpace(c.WithDefaults().EventTopicPrefix) + ".worker.events"
}

// WithDefaults returns a copy of c with every blank field replaced by the
// corresponding DefaultNib value. Non-blank fields are preserved verbatim so a
// caller can override a single prefix without restating the whole table.
func (c Config) WithDefaults() Config {
	defaults := DefaultNib()
	if strings.TrimSpace(c.AppName) == "" {
		c.AppName = defaults.AppName
	}
	if strings.TrimSpace(c.PubSubName) == "" {
		c.PubSubName = defaults.PubSubName
	}
	if strings.TrimSpace(c.EventTopicPrefix) == "" {
		c.EventTopicPrefix = defaults.EventTopicPrefix
	}
	if strings.TrimSpace(c.EnvVarPrefix) == "" {
		c.EnvVarPrefix = defaults.EnvVarPrefix
	}
	if strings.TrimSpace(c.PlanExtension) == "" {
		c.PlanExtension = defaults.PlanExtension
	}
	if strings.TrimSpace(c.ToolPrefix) == "" {
		c.ToolPrefix = defaults.ToolPrefix
	}
	if strings.TrimSpace(c.ContainerRootDir) == "" {
		c.ContainerRootDir = defaults.ContainerRootDir
	}
	return c
}
