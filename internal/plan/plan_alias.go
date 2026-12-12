// Package plan is the compatibility facade kept for the gradual Stage 12
// migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain constant /
// function forward to github.com/lonegunmanb/sofa/nib/plan. New code must import
// the nib package directly; slice 191 deletes this package.
package plan

import (
	nibplan "github.com/lonegunmanb/sofa/nib/plan"
	"github.com/zclconf/go-cty/cty"
)

const (
	FormatVersion             = nibplan.FormatVersion
	DefaultMaxSingleFileBytes = nibplan.DefaultMaxSingleFileBytes
	DefaultMaxTotalBytes      = nibplan.DefaultMaxTotalBytes
	DefaultMaxEntries         = nibplan.DefaultMaxEntries
)

type (
	ArchiveSource      = nibplan.ArchiveSource
	Args               = nibplan.Args
	LoadArchiveOptions = nibplan.LoadArchiveOptions
	LoadedArchive      = nibplan.LoadedArchive
	Manifest           = nibplan.Manifest
	ModuleSpec         = nibplan.ModuleSpec
	NodeSpec           = nibplan.NodeSpec
	Origin             = nibplan.Origin
	OutputSpec         = nibplan.OutputSpec
	Plan               = nibplan.Plan
	ToolSpec           = nibplan.ToolSpec
)

func ContainsSensitiveValues(planned *Plan) bool { return nibplan.ContainsSensitiveValues(planned) }

func Display(planned *Plan) (string, error) { return nibplan.Display(planned) }

func DisplayValues(values map[string]cty.Value) (string, error) {
	return nibplan.DisplayValues(values)
}

func IsMCPResourceID(value string) bool { return nibplan.IsMCPResourceID(value) }

func IsMCPToolID(value string) bool { return nibplan.IsMCPToolID(value) }

func IsToolID(value string) bool { return nibplan.IsToolID(value) }

func LoadArchive(archivePath, extractDir string, opts LoadArchiveOptions) (*LoadedArchive, error) {
	return nibplan.LoadArchive(archivePath, extractDir, opts)
}

func Marshal(planned *Plan) ([]byte, error) { return nibplan.Marshal(planned) }

func New(args Args) (*Plan, error) { return nibplan.New(args) }

func NormalizeSkillDirectories(planned *Plan, source ArchiveSource) (*Plan, error) {
	return nibplan.NormalizeSkillDirectories(planned, source)
}

func SaveArchive(archivePath string, planned *Plan, source ArchiveSource) error {
	return nibplan.SaveArchive(archivePath, planned, source)
}

func Unmarshal(encoded []byte) (*Plan, error) { return nibplan.Unmarshal(encoded) }
