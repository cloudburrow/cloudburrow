package byoc

import (
	"encoding/json"
	"fmt"
)

// Policy is the least-privilege grant a cloud's connection needs (#2209):
// every action CloudBurrow's calls use, and nothing else, as a document an
// administrator applies in the cloud's own console. CloudBurrow never
// applies it itself: it does not create users, roles or policies in the
// user's account beyond the VM's own (the Session Manager role on AWS, the
// VM's self-deallocate assignment on Azure).
type Policy struct {
	Cloud Cloud `json:"cloud"`
	// Kind is what the document is: "IAM policy" or "Azure custom role".
	Kind string `json:"kind"`
	// Name is the policy's or the role's name.
	Name string `json:"name"`
	// Filename is what the console downloads it as.
	Filename string `json:"filename"`
	// Document is the JSON to paste: an IAM policy document, or an Azure
	// role definition in the form the portal's JSON tab and the REST API
	// take.
	Document json.RawMessage `json:"document"`
	// Permissions is each action, with why, in plain words.
	Permissions []Permission `json:"permissions"`
	// Steps says how an administrator applies it, click by click.
	Steps []string `json:"steps"`
	// Scope is the account the document is for ("" for any): an Azure
	// role's assignable scope names the subscription.
	Scope string `json:"scope,omitempty"`
}

// PolicyDriver is a Driver that ships the least-privilege grant its
// provider needs. account is the AWS account ID or the Azure subscription
// ID, or "" when no connection is chosen yet.
type PolicyDriver interface {
	Policy(account string) (Policy, error)
}

// Policy is cloud's least-privilege grant for account (an AWS account ID
// or an Azure subscription ID; "" for any). conn, when set, is a
// connection whose account it is for, and whose cloud is cloud's.
func (m *Manager) Policy(cloud Cloud, conn, account string) (Policy, error) {
	if conn != "" && account != "" {
		return Policy{}, fmt.Errorf("give a connection or an account, not both")
	}
	if conn != "" {
		c, err := m.Connection(conn)
		if err != nil {
			return Policy{}, err
		}
		if cloud == "" {
			cloud = c.Cloud
		}
		if c.Cloud != cloud {
			return Policy{}, fmt.Errorf("connection %s is %s, not %s", conn, c.Cloud, cloud)
		}
		account = c.AccountID
	}
	d, ok := m.drivers[cloud]
	if !ok {
		return Policy{}, fmt.Errorf("cloud %q: %w", cloud, ErrNotFound)
	}
	pd, ok := d.(PolicyDriver)
	if !ok {
		return Policy{}, fmt.Errorf("cloud %s ships no policy: %w", cloud, ErrNotFound)
	}
	return pd.Policy(account)
}
