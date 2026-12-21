package service

import (
	"fmt"

	"github.com/giantswarm/connector-manager/internal/apperr"
)

// Owner names whose connectors a call acts on.
type Owner struct {
	// Organization is the name of an Organization: its connectors, in the
	// namespace its status reports. Empty: the platform's Public connectors.
	Organization string
	// Public, with Organization, is the organization's public namespace in
	// namespace of its own.
	Public bool
}

// check refuses public without an organization.
func (o Owner) check() error {
	if o.Public && o.Organization == "" {
		return fmt.Errorf("%w: public needs organization: it chooses that organization's public namespace; without organization the call acts on the platform's Public connectors", apperr.ErrInvalid)
	}
	return nil
}
