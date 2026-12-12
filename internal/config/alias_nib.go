package config

// Transitional aliases onto the extracted nib substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/config instead. This file only exists so that
// not-yet-migrated callers keep compiling; it will be removed once the
// imports are rewritten.

import config "github.com/lonegunmanb/sofa/nib/config"

var Functions = config.Functions

var LoadDirectoryContext = config.LoadDirectoryContext

type Loaded = config.Loaded

var NewBaseConfig = config.NewBaseConfig

type SourceFile = config.SourceFile
