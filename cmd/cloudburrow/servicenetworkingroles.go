package main

import (
	"context"
	"fmt"
	"slices"

	"cloud.google.com/go/iam/apiv1/iampb"

	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
)

// serviceNetworkingRoles is Service Networking's roles.add (#2489): each
// (role, member) binding is added to the IAM policy of project, the
// Shared VPC host project of the consumer network, through the project
// registry's IAM API.
func (s *computeService) serviceNetworkingRoles(project string, bindings [][2]string) error {
	reg := s.reg()
	if reg == nil {
		return fmt.Errorf("no project registry")
	}
	api := resourcemanager.NewProjectsServer(reg)
	ctx := context.Background()
	pol, err := api.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: resourcemanager.V3Name(project)})
	if err != nil {
		return err
	}
	for _, b := range bindings {
		found := false
		for _, have := range pol.Bindings {
			if have.Role == b[0] && have.Condition == nil {
				if !slices.Contains(have.Members, b[1]) {
					have.Members = append(have.Members, b[1])
				}
				found = true
				break
			}
		}
		if !found {
			pol.Bindings = append(pol.Bindings, &iampb.Binding{Role: b[0], Members: []string{b[1]}})
		}
	}
	_, err = api.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: resourcemanager.V3Name(project), Policy: pol})
	return err
}
