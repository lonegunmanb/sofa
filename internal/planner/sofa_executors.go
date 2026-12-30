package planner

import (
	"errors"

	"github.com/lonegunmanb/golden"
)

type executorRequirement struct {
	Source  string
	Version string
}

func parseRequiredExecutors(_ []*golden.HclBlock) (map[string]executorRequirement, error) {
	return nil, errors.New("required_executors parsing is pending")
}
