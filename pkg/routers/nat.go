package routers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"

	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
)

// NATFilter is the destination filter part of a UniFi NAT policy.
type NATFilter struct {
	FilterType string `json:"filter_type,omitempty"`
	Port       string `json:"port,omitempty"`
}

// NATPolicy is the subset of a UniFi Network v2 NAT policy managed by this
// controller. Raw preserves server-managed and unowned fields for updates.
type NATPolicy struct {
	ID                string    `json:"_id,omitempty"`
	SiteID            string    `json:"site_id,omitempty"`
	Type              string    `json:"type,omitempty"`
	Enabled           bool      `json:"enabled"`
	Description       string    `json:"description,omitempty"`
	Protocol          string    `json:"protocol,omitempty"`
	InInterface       string    `json:"in_interface,omitempty"`
	IPAddress         string    `json:"ip_address,omitempty"`
	Port              string    `json:"port,omitempty"`
	DestinationFilter NATFilter `json:"destination_filter,omitempty"`
	Logging           bool      `json:"logging,omitempty"`
	IPVersion         string    `json:"ip_version,omitempty"`
	RuleIndex         *int32    `json:"rule_index,omitempty"`

	Raw map[string]any `json:"-"`
}

// WANNetwork is a WAN network as exposed for name-to-ID resolution.
type WANNetwork struct {
	ID   string
	Name string
}

var _ NATRouter = &UnifiRouter{}

// NATRouter is implemented by routers that can manage NAT policies and WAN
// networks in addition to standard port forwards.
type NATRouter interface {
	Router
	ListNATRules(ctx context.Context) ([]*NATPolicy, error)
	CreateNATRule(ctx context.Context, policy *NATPolicy) (*NATPolicy, error)
	UpdateNATRule(ctx context.Context, existing *NATPolicy, desired *NATPolicy) (*NATPolicy, error)
	DeleteNATRule(ctx context.Context, id string) error
	ListWANNetworks(ctx context.Context) ([]WANNetwork, error)
}

func (router *UnifiRouter) natCollectionPath() string {
	return "/proxy/network/v2/api/site/" + url.PathEscape(router.SiteID) + "/nat"
}

func (router *UnifiRouter) natItemPath(id string) string {
	return router.natCollectionPath() + "/" + url.PathEscape(id)
}

// ListNATRules returns every NAT policy on the site.
func (router *UnifiRouter) ListNATRules(ctx context.Context) ([]*NATPolicy, error) {
	var raw json.RawMessage
	err := router.withAuthRetry(ctx, "ListNATRules", func() error {
		return router.Client.Do(ctx, "GET", router.natCollectionPath(), nil, &raw)
	})
	if err != nil {
		return nil, err
	}

	objects, err := decodeNATList(raw)
	if err != nil {
		return nil, err
	}
	result := make([]*NATPolicy, 0, len(objects))
	for _, obj := range objects {
		policy, err := natPolicyFromRaw(obj)
		if err != nil {
			return nil, err
		}
		result = append(result, policy)
	}
	return result, nil
}

// CreateNATRule creates a DNAT policy.
func (router *UnifiRouter) CreateNATRule(ctx context.Context, policy *NATPolicy) (*NATPolicy, error) {
	payload := map[string]any{}
	applyNATDesired(payload, policy)
	var raw json.RawMessage
	err := router.withAuthRetry(ctx, "CreateNATRule", func() error {
		return router.Client.Do(ctx, "POST", router.natCollectionPath(), natPayload{values: payload}, &raw)
	})
	if err != nil {
		return nil, err
	}

	obj, err := decodeNATObject(raw)
	if err != nil {
		return nil, err
	}
	if obj == nil {
		return &NATPolicy{Raw: payload}, nil
	}
	created, err := natPolicyFromRaw(obj)
	if err != nil {
		return nil, err
	}
	if created.ID == "" {
		created.ID = policy.ID
	}
	return created, nil
}

// UpdateNATRule updates the existing policy, preserving fields this
// controller does not own.
func (router *UnifiRouter) UpdateNATRule(ctx context.Context, existing *NATPolicy, desired *NATPolicy) (*NATPolicy, error) {
	if existing == nil || existing.ID == "" {
		return nil, fmt.Errorf("cannot update NAT rule without existing ID")
	}

	merged := map[string]any{}
	if existing.Raw != nil {
		for key, value := range existing.Raw {
			merged[key] = value
		}
	}
	applyNATDesired(merged, desired)

	var raw json.RawMessage
	err := router.withAuthRetry(ctx, "UpdateNATRule", func() error {
		return router.Client.Do(ctx, "PUT", router.natItemPath(existing.ID), natPayload{values: merged}, &raw)
	})
	if err != nil {
		return nil, err
	}
	obj, err := decodeNATObject(raw)
	if err != nil {
		return nil, err
	}
	if obj == nil {
		return &NATPolicy{Raw: merged}, nil
	}
	updated, err := natPolicyFromRaw(obj)
	if err != nil {
		return nil, err
	}
	if updated.ID == "" {
		updated.ID = existing.ID
	}
	return updated, nil
}

// DeleteNATRule deletes a NAT policy by ID.
func (router *UnifiRouter) DeleteNATRule(ctx context.Context, id string) error {
	if id == "" {
		return fmt.Errorf("cannot delete NAT rule without ID")
	}
	return router.withAuthRetry(ctx, "DeleteNATRule", func() error {
		return router.Client.Do(ctx, "DELETE", router.natItemPath(id), nil, nil)
	})
}

// ListWANNetworks lists UniFi networks whose purpose is WAN.
func (router *UnifiRouter) ListWANNetworks(ctx context.Context) ([]WANNetwork, error) {
	var result []WANNetwork
	err := router.withAuthRetry(ctx, "ListWANNetworks", func() error {
		networks, err := router.Client.ListNetwork(ctx, router.SiteID)
		if err != nil {
			return err
		}
		result = result[:0]
		for _, network := range networks {
			if network.Purpose == "wan" {
				result = append(result, WANNetwork{ID: network.ID, Name: network.Name})
			}
		}
		return nil
	})
	if err != nil {
		ctrllog.FromContext(ctx).Error(err, "Failed to list WAN networks")
		return nil, err
	}
	return result, nil
}

func decodeNATList(raw json.RawMessage) ([]map[string]any, error) {
	if len(raw) == 0 {
		return nil, nil
	}

	var list []map[string]any
	if err := json.Unmarshal(raw, &list); err == nil {
		return list, nil
	}

	var wrapped struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(raw, &wrapped); err != nil {
		return nil, fmt.Errorf("decoding NAT policy list: %w", err)
	}
	if wrapped.Data == nil {
		return nil, fmt.Errorf("decoding NAT policy list: response is neither an array nor an object with a data array")
	}
	return wrapped.Data, nil
}

func decodeNATObject(raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("decoding NAT policy response: %w", err)
	}
	if nested, ok := obj["data"].(map[string]any); ok {
		return nested, nil
	}
	if list, ok := obj["data"].([]any); ok && len(list) > 0 {
		if first, ok := list[0].(map[string]any); ok {
			return first, nil
		}
	}
	return obj, nil
}

// natPayload marshals as a raw JSON object while presenting a struct to the
// library's request validator, which rejects map values outright.
type natPayload struct {
	values map[string]any
}

func (p natPayload) MarshalJSON() ([]byte, error) {
	return json.Marshal(p.values)
}

func natPolicyFromRaw(raw map[string]any) (*NATPolicy, error) {
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("re-encoding NAT policy: %w", err)
	}
	var policy NATPolicy
	if err := json.Unmarshal(encoded, &policy); err != nil {
		return nil, fmt.Errorf("decoding NAT policy: %w", err)
	}
	if policy.ID == "" {
		if id, ok := raw["id"].(string); ok {
			policy.ID = id
		}
	}
	policy.Raw = raw
	return &policy, nil
}

func applyNATDesired(dst map[string]any, desired *NATPolicy) {
	dst["type"] = "DNAT"
	dst["enabled"] = desired.Enabled
	dst["description"] = desired.Description
	dst["protocol"] = desired.Protocol
	dst["in_interface"] = desired.InInterface
	dst["ip_address"] = desired.IPAddress
	dst["port"] = desired.Port
	dst["logging"] = desired.Logging
	dst["ip_version"] = "IPV4"

	// UniFi's v2 create endpoint returns an HTML 500 unless these API
	// defaults are present. Preserve server values on updates.
	setDefault(dst, "exclude", false)
	setDefault(dst, "pppoe_use_base_interface", false)
	setDefault(dst, "is_predefined", false)
	setDefault(dst, "setting_preference", "manual")
	if _, ok := dst["source_filter"].(map[string]any); !ok {
		dst["source_filter"] = map[string]any{
			"filter_type":        "NONE",
			"firewall_group_ids": []any{},
			"invert_address":     false,
			"invert_port":        false,
		}
	}

	filter := map[string]any{
		"firewall_group_ids": []any{},
		"invert_address":     false,
		"invert_port":        false,
	}
	if existing, ok := dst["destination_filter"].(map[string]any); ok {
		for key, value := range existing {
			filter[key] = value
		}
	}
	filter["filter_type"] = "ADDRESS_AND_PORT"
	filter["port"] = desired.DestinationFilter.Port
	dst["destination_filter"] = filter

	if desired.RuleIndex != nil {
		dst["rule_index"] = *desired.RuleIndex
	}
}

func setDefault(dst map[string]any, key string, value any) {
	if _, ok := dst[key]; !ok {
		dst[key] = value
	}
}
