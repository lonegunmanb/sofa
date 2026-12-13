package model

import "fmt"

// AllocatedDevice is one concrete device a scheduler handed to a single lease.
// Sandbox adapters render it as a CDI flag or a device visibility environment
// entry; it is never decoded from HCL.
type AllocatedDevice struct {
	Vendor string `json:"vendor"`
	Type   string `json:"type"`
	ID     string `json:"id"`
}

// Validate checks that an allocated device has the minimum identifying fields.
func (d AllocatedDevice) Validate() error {
	if d.Type == "" {
		return fmt.Errorf("allocated device type is required")
	}
	if d.ID == "" {
		return fmt.Errorf("allocated device id is required")
	}
	return nil
}
