package panel

import (
	"errors"
	"slices"
	"strings"
	"unicode/utf8"
)

// AlyraIngress is scoped to one protocol instance, not the entire server.
type AlyraIngress struct {
	Services   map[string]string `json:"services"`
	AllowPlain bool              `json:"allow_plain"`
	Revision   string            `json:"revision"`
}

type AlyraAccess struct {
	ServiceIDs []string `json:"service_ids"`
	AllowPlain bool     `json:"allow_plain"`
	Revision   string   `json:"revision"`
}

func (c *NodeClient) SetAppliedIngress(p *AlyraIngress) {
	c.appliedIngress.Store(p)
}

func (p *AlyraIngress) Routes() []string {
	if p == nil {
		return nil
	}
	routes := make([]string, 0, len(p.Services)+1)
	for id := range p.Services {
		routes = append(routes, id)
	}
	slices.Sort(routes)
	if p.AllowPlain {
		routes = append(routes, "")
	}
	return routes
}

func (p *AlyraIngress) ValidateUsers(users []UserInfo) error {
	if p == nil {
		for _, u := range users {
			if u.AlyraAccess != nil {
				return errors.New("alyra: access without ingress policy")
			}
		}
		return nil
	}
	// An explicit deny-all policy can have no routes (all bindings disabled).
	if p.Services == nil || p.Revision == "" {
		return errors.New("alyra: incomplete ingress policy")
	}
	for id, node := range p.Services {
		if id == "" || strings.TrimSpace(id) != id || len(id) > 128 || !utf8.ValidString(id) || node == "" {
			return errors.New("alyra: invalid service binding")
		}
	}
	seen := make(map[string]struct{}, len(users))
	for _, u := range users {
		a := u.AlyraAccess
		if a == nil || a.Revision != p.Revision || (a.AllowPlain && !p.AllowPlain) {
			return errors.New("alyra: inconsistent access snapshot")
		}
		if _, ok := seen[u.Uuid]; ok || u.Uuid == "" || u.Id <= 0 {
			return errors.New("alyra: ambiguous subscription")
		}
		seen[u.Uuid] = struct{}{}
		for _, id := range a.ServiceIDs {
			if _, ok := p.Services[id]; !ok {
				return errors.New("alyra: unbound service in access snapshot")
			}
		}
	}
	return nil
}

func (p *AlyraIngress) UsersFor(serviceID string, users []UserInfo) []UserInfo {
	if p == nil {
		return users
	}
	var result []UserInfo
	for _, user := range users {
		a := user.AlyraAccess
		if a == nil || a.Revision != p.Revision {
			continue
		}
		if (serviceID == "" && a.AllowPlain && p.AllowPlain) || (serviceID != "" && p.Services[serviceID] != "" && slices.Contains(a.ServiceIDs, serviceID)) {
			result = append(result, user)
		}
	}
	return result
}
