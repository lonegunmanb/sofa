package module

// Transitional aliases onto the extracted nib substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/module instead. This file only exists so that
// not-yet-migrated callers keep compiling; it will be removed once the
// imports are rewritten.

import module "github.com/lonegunmanb/sofa/nib/module"

var CopyCleanDirectory = module.CopyCleanDirectory

var Directory = module.Directory

var Fetch = module.Fetch

type FetchFunc = module.FetchFunc

var Init = module.Init

type InitOptions = module.InitOptions

var IsLocalSource = module.IsLocalSource

var RedactSource = module.RedactSource

var RedactSourceInError = module.RedactSourceInError

var SingleLabel = module.SingleLabel
