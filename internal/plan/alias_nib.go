package plan

// Transitional aliases onto the extracted nib substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/plan instead. This file only exists so that
// not-yet-migrated callers keep compiling; it will be removed once the
// imports are rewritten.

import plan "github.com/lonegunmanb/sofa/nib/plan"

type ArchiveSource = plan.ArchiveSource

type Args = plan.Args

var ContainsSensitiveValues = plan.ContainsSensitiveValues

const DefaultMaxEntries = plan.DefaultMaxEntries

const DefaultMaxSingleFileBytes = plan.DefaultMaxSingleFileBytes

const DefaultMaxTotalBytes = plan.DefaultMaxTotalBytes

var Display = plan.Display

var DisplayValues = plan.DisplayValues

const FormatVersion = plan.FormatVersion

var IsMCPResourceID = plan.IsMCPResourceID

var IsMCPToolID = plan.IsMCPToolID

var IsToolID = plan.IsToolID

var LoadArchive = plan.LoadArchive

type LoadArchiveOptions = plan.LoadArchiveOptions

type LoadedArchive = plan.LoadedArchive

type Manifest = plan.Manifest

var Marshal = plan.Marshal

type ModuleSpec = plan.ModuleSpec

var New = plan.New

type NodeSpec = plan.NodeSpec

var NormalizeSkillDirectories = plan.NormalizeSkillDirectories

type Origin = plan.Origin

type OutputSpec = plan.OutputSpec

type Plan = plan.Plan

var SaveArchive = plan.SaveArchive

type ToolSpec = plan.ToolSpec

var Unmarshal = plan.Unmarshal
