package sofahooks

import runsofahooks "github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"

type Hooks = runsofahooks.Hooks

func New() *Hooks { return runsofahooks.New() }
