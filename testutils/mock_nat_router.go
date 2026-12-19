package testutils

import (
	"context"
	"fmt"
	"sync"

	"unifi-port-forward/pkg/routers"

	"github.com/filipowm/go-unifi/unifi"
)

// MockNATRouter adds NAT policy operations to the ordinary mock router.
type MockNATRouter struct {
	*MockRouter

	mu                 sync.Mutex
	NATPolicies        []*routers.NATPolicy
	WANNetworks        []routers.WANNetwork
	nextNATID          int
	nextIndex          int32
	omitCreateID       bool
	failCreate         bool
	failCreateAfter    bool
	requireCreateIndex bool
	failDelete         bool
}

func NewMockNATRouter() *MockNATRouter {
	return &MockNATRouter{
		MockRouter: NewMockRouter(),
		nextNATID:  1,
		nextIndex:  10,
	}
}

func (m *MockNATRouter) ListNATRules(ctx context.Context) ([]*routers.NATPolicy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]*routers.NATPolicy, 0, len(m.NATPolicies))
	for _, policy := range m.NATPolicies {
		result = append(result, cloneNATPolicy(policy))
	}
	return result, nil
}

func (m *MockNATRouter) CreateNATRule(ctx context.Context, policy *routers.NATPolicy) (*routers.NATPolicy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failCreate {
		return nil, fmt.Errorf("simulated create failure")
	}
	if m.requireCreateIndex && policy.RuleIndex == nil {
		return nil, &unifi.ServerError{
			StatusCode: 400,
			Message:    "Invalid parameters: duplicate rule_index",
			ErrorCode:  "api.err.NatRuleInvalidParameters",
		}
	}
	created := cloneNATPolicy(policy)
	created.ID = fmt.Sprintf("nat-%d", m.nextNATID)
	m.nextNATID++
	if created.RuleIndex == nil {
		idx := m.nextIndex
		m.nextIndex++
		created.RuleIndex = &idx
	}
	created.Raw = map[string]any{"_id": created.ID}
	m.NATPolicies = append(m.NATPolicies, created)
	if m.failCreateAfter {
		return nil, fmt.Errorf("simulated lost create response")
	}
	result := cloneNATPolicy(created)
	if m.omitCreateID {
		result.ID = ""
	}
	return result, nil
}

func (m *MockNATRouter) UpdateNATRule(ctx context.Context, existing *routers.NATPolicy, desired *routers.NATPolicy) (*routers.NATPolicy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, policy := range m.NATPolicies {
		if policy.ID != existing.ID {
			continue
		}
		updated := cloneNATPolicy(desired)
		updated.ID = policy.ID
		if desired.RuleIndex == nil {
			updated.RuleIndex = policy.RuleIndex
		}
		updated.Raw = policy.Raw
		// Preserve an unowned field to model the real read-modify-write path.
		if updated.Raw == nil {
			updated.Raw = map[string]any{}
		}
		updated.Raw["_id"] = updated.ID
		m.NATPolicies[i] = updated
		return cloneNATPolicy(updated), nil
	}
	return nil, fmt.Errorf("NAT policy %s not found", existing.ID)
}

func (m *MockNATRouter) DeleteNATRule(ctx context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failDelete {
		return fmt.Errorf("simulated delete failure")
	}
	for i, policy := range m.NATPolicies {
		if policy.ID == id {
			m.NATPolicies = append(m.NATPolicies[:i], m.NATPolicies[i+1:]...)
			return nil
		}
	}
	return fmt.Errorf("NAT policy %s not found", id)
}

func (m *MockNATRouter) ListWANNetworks(ctx context.Context) ([]routers.WANNetwork, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]routers.WANNetwork, len(m.WANNetworks))
	copy(result, m.WANNetworks)
	return result, nil
}

func cloneNATPolicy(policy *routers.NATPolicy) *routers.NATPolicy {
	if policy == nil {
		return nil
	}
	out := *policy
	if policy.RuleIndex != nil {
		idx := *policy.RuleIndex
		out.RuleIndex = &idx
	}
	if policy.Raw != nil {
		out.Raw = make(map[string]any, len(policy.Raw))
		for k, v := range policy.Raw {
			out.Raw[k] = v
		}
	}
	return &out
}

func (m *MockNATRouter) SetWANNetworks(networks ...routers.WANNetwork) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.WANNetworks = networks
}

func (m *MockNATRouter) AddManualNATPolicy(policy *routers.NATPolicy) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if policy.ID == "" {
		policy.ID = fmt.Sprintf("nat-%d", m.nextNATID)
		m.nextNATID++
	}
	policy.Raw = map[string]any{"_id": policy.ID}
	m.NATPolicies = append(m.NATPolicies, cloneNATPolicy(policy))
}

func (m *MockNATRouter) SetNATPolicyIndex(id string, index int32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, policy := range m.NATPolicies {
		if policy.ID == id {
			idx := index
			policy.RuleIndex = &idx
		}
	}
}

func (m *MockNATRouter) NATRuleCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.NATPolicies)
}

func (m *MockNATRouter) SetOmitCreateID(omit bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.omitCreateID = omit
}

func (m *MockNATRouter) SetDeleteFailure(fail bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failDelete = fail
}

func (m *MockNATRouter) SetFailCreateAfterCreate(fail bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failCreateAfter = fail
}

func (m *MockNATRouter) SetCreateFailure(fail bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failCreate = fail
}

func (m *MockNATRouter) SetRequireCreateIndex(require bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requireCreateIndex = require
}

func (m *MockNATRouter) MutateNATPolicy(id string, mutate func(*routers.NATPolicy)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, policy := range m.NATPolicies {
		if policy.ID == id {
			mutate(policy)
		}
	}
}
