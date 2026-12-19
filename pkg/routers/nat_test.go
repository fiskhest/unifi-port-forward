package routers

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/filipowm/go-unifi/unifi"
)

func TestDecodeNATListShapes(t *testing.T) {
	for _, body := range []string{
		`[{"_id":"a","description":"one"}]`,
		`{"data":[{"_id":"a","description":"one"}]}`,
	} {
		items, err := decodeNATList(json.RawMessage(body))
		if err != nil || len(items) != 1 || items[0]["_id"] != "a" {
			t.Fatalf("decode %s: items=%v err=%v", body, items, err)
		}
	}
}

func TestNATPayloadPreservesUnownedFields(t *testing.T) {
	raw := map[string]any{
		"_id":           "abc",
		"source_filter": map[string]any{"filter_type": "NONE"},
		"exclude":       true,
		"destination_filter": map[string]any{
			"filter_type": "NONE",
			"port":        "0",
			"extra":       "keep",
		},
	}
	existing := &NATPolicy{ID: "abc", Raw: raw}
	desired := &NATPolicy{
		Type: "DNAT", Enabled: true, Description: "x", Protocol: "tcp",
		InInterface: "wan-id", IPAddress: "192.168.2.2", Port: "8080",
		DestinationFilter: NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "8080"},
	}
	merged := map[string]any{}
	for k, v := range existing.Raw {
		merged[k] = v
	}
	applyNATDesired(merged, desired)

	if merged["source_filter"] == nil || merged["exclude"] != true {
		t.Fatalf("unowned fields dropped: %+v", merged)
	}
	if merged["_id"] != "abc" {
		t.Fatalf("ID dropped: %+v", merged)
	}
	if merged["protocol"] != "tcp" || merged["in_interface"] != "wan-id" {
		t.Fatalf("desired fields missing: %+v", merged)
	}
	filter, ok := merged["destination_filter"].(map[string]any)
	if !ok || filter["filter_type"] != "ADDRESS_AND_PORT" || filter["port"] != "8080" {
		t.Fatalf("desired filter fields missing: %+v", merged)
	}
	if filter["extra"] != "keep" {
		t.Fatalf("unowned nested filter field dropped: %+v", filter)
	}
	if raw["destination_filter"].(map[string]any)["extra"] != "keep" ||
		raw["destination_filter"].(map[string]any)["filter_type"] != "NONE" {
		t.Fatalf("existing raw object was mutated: %+v", raw["destination_filter"])
	}
	if _, ok := merged["rule_index"]; ok {
		t.Fatalf("unmanaged index must not be sent: %+v", merged)
	}
	if merged["exclude"] != true || merged["setting_preference"] != "manual" {
		t.Fatalf("update defaults/unowned fields wrong: %+v", merged)
	}
	if merged["source_filter"].(map[string]any)["filter_type"] != "NONE" {
		t.Fatalf("existing source_filter was replaced: %+v", merged["source_filter"])
	}
}

func TestNATCreatePayloadIncludesUIDefaultFields(t *testing.T) {
	payload := map[string]any{}
	applyNATDesired(payload, &NATPolicy{
		Type: "DNAT", Enabled: true, Description: "x", Protocol: "tcp",
		InInterface: "wan-id", IPAddress: "192.168.2.2", Port: "8080",
		DestinationFilter: NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "8080"},
	})
	for key, want := range map[string]any{
		"exclude":                  false,
		"pppoe_use_base_interface": false,
		"is_predefined":            false,
		"setting_preference":       "manual",
	} {
		if got, ok := payload[key]; !ok || got != want {
			t.Fatalf("%s = %#v (present=%v), want %#v", key, got, ok, want)
		}
	}
	source, ok := payload["source_filter"].(map[string]any)
	if !ok || source["filter_type"] != "NONE" || source["firewall_group_ids"] == nil ||
		source["invert_address"] != false || source["invert_port"] != false {
		t.Fatalf("source_filter = %#v, want NONE defaults", payload["source_filter"])
	}
	filter, ok := payload["destination_filter"].(map[string]any)
	if !ok || filter["filter_type"] != "ADDRESS_AND_PORT" || filter["port"] != "8080" ||
		filter["firewall_group_ids"] == nil || filter["invert_address"] != false || filter["invert_port"] != false {
		t.Fatalf("destination_filter = %#v, want complete ADDRESS_AND_PORT filter", payload["destination_filter"])
	}
}

type recordingDoClient struct {
	unifi.Client
	do             func(ctx context.Context, method, apiPath string, reqBody, respBody any) error
	networks       []unifi.Network
	seenSite       string
	listNetworkErr error
}

func (c *recordingDoClient) Do(ctx context.Context, method, apiPath string, reqBody, respBody any) error {
	return c.do(ctx, method, apiPath, reqBody, respBody)
}

func (c *recordingDoClient) ListNetwork(ctx context.Context, site string) ([]unifi.Network, error) {
	c.seenSite = site
	if c.listNetworkErr != nil {
		return nil, c.listNetworkErr
	}
	return c.networks, nil
}

func TestListWANNetworksFiltersPurpose(t *testing.T) {
	client := &recordingDoClient{networks: []unifi.Network{
		{ID: "wan1", Name: "WAN", Purpose: "wan"},
		{ID: "lan1", Name: "LAN", Purpose: "corporate"},
		{ID: "wan2", Name: "WAN2", Purpose: "wan"},
	}}
	router := &UnifiRouter{SiteID: "site-a", Client: client, usesAPIKey: true}
	got, err := router.ListWANNetworks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if client.seenSite != "site-a" {
		t.Fatalf("site = %q, want site-a", client.seenSite)
	}
	if len(got) != 2 || got[0].ID != "wan1" || got[1].ID != "wan2" {
		t.Fatalf("unexpected WAN networks: %+v", got)
	}
}

func TestNATAdapterUsesV2EndpointsAndPreservesFields(t *testing.T) {
	var putBody, postBody map[string]any
	deleted := false
	client := &recordingDoClient{
		do: func(ctx context.Context, method, apiPath string, reqBody, respBody any) error {
			var raw *json.RawMessage
			if respBody != nil {
				raw = respBody.(*json.RawMessage)
			}
			switch method {
			case "GET":
				if apiPath != "/proxy/network/v2/api/site/default/nat" {
					t.Errorf("unexpected list path %q", apiPath)
				}
				*raw = json.RawMessage(`[{"_id":"abc","type":"DNAT","description":"old","protocol":"tcp","in_interface":"wan-id","ip_address":"192.168.2.2","port":"8080","enabled":true,"destination_filter":{"filter_type":"ADDRESS_AND_PORT","port":"8080"},"source_filter":{"filter_type":"NONE"},"rule_index":7}]`)
			case "POST":
				if apiPath != "/proxy/network/v2/api/site/default/nat" {
					t.Errorf("unexpected create path %q", apiPath)
				}
				encoded, err := json.Marshal(reqBody)
				if err != nil {
					t.Errorf("marshal POST: %v", err)
				}
				if err := json.Unmarshal(encoded, &postBody); err != nil {
					t.Errorf("decode POST: %v", err)
				}
				*raw = json.RawMessage(`{"_id":"new"}`)
			case "PUT":
				if apiPath != "/proxy/network/v2/api/site/default/nat/abc" {
					t.Errorf("unexpected update path %q", apiPath)
				}
				encoded, err := json.Marshal(reqBody)
				if err != nil {
					t.Errorf("marshal PUT: %v", err)
				}
				if err := json.Unmarshal(encoded, &putBody); err != nil {
					t.Errorf("decode PUT: %v", err)
				}
				*raw = json.RawMessage(`{"_id":"abc"}`)
			case "DELETE":
				if apiPath != "/proxy/network/v2/api/site/default/nat/new" {
					t.Errorf("unexpected delete path %q", apiPath)
				}
				deleted = true
			default:
				t.Errorf("unexpected request %s %s", method, apiPath)
			}
			return nil
		},
	}
	router := &UnifiRouter{SiteID: "default", Client: client, usesAPIKey: true}
	existingList, err := router.ListNATRules(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(existingList) != 1 || existingList[0].ID != "abc" || existingList[0].DestinationFilter.Port != "8080" {
		t.Fatalf("unexpected list: %+v", existingList)
	}

	created, err := router.CreateNATRule(context.Background(), &NATPolicy{
		Type: "DNAT", Enabled: true, Description: "created", Protocol: "tcp",
		InInterface: "wan-id", IPAddress: "192.168.2.4", Port: "8080",
		DestinationFilter: NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "8080"},
		RuleIndex:         func() *int32 { v := int32(9); return &v }(),
	})
	if err != nil || created.ID != "new" {
		t.Fatalf("create failed: %+v err=%v", created, err)
	}
	if postBody["type"] != "DNAT" || postBody["rule_index"] != float64(9) ||
		postBody["setting_preference"] != "manual" || postBody["source_filter"] == nil ||
		postBody["destination_filter"] == nil {
		t.Fatalf("unexpected POST payload: %+v", postBody)
	}
	if err := router.DeleteNATRule(context.Background(), "new"); err != nil || !deleted {
		t.Fatalf("delete failed: deleted=%v err=%v", deleted, err)
	}

	desired := &NATPolicy{
		Type: "DNAT", Enabled: true, Description: "new", Protocol: "tcp",
		InInterface: "wan-id", IPAddress: "192.168.2.3", Port: "8080",
		DestinationFilter: NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "8080"},
	}
	if _, err := router.UpdateNATRule(context.Background(), existingList[0], desired); err != nil {
		t.Fatal(err)
	}
	if putBody["source_filter"] == nil || putBody["rule_index"] == nil {
		t.Fatalf("unowned fields lost in PUT: %+v", putBody)
	}
	if putBody["ip_address"] != "192.168.2.3" {
		t.Fatalf("desired field not sent: %+v", putBody)
	}
}

func TestDecodeNATFallbacksAndErrors(t *testing.T) {
	if got, err := decodeNATList(nil); err != nil || got != nil {
		t.Fatalf("empty NAT list = %v, %v; want nil, nil", got, err)
	}
	for _, body := range []string{`not-json`, `{"data":null}`, `{"data":"bad"}`} {
		if _, err := decodeNATList(json.RawMessage(body)); err == nil {
			t.Fatalf("decodeNATList(%s) should fail", body)
		}
	}
	if got, err := decodeNATList(json.RawMessage(`{"data":[]}`)); err != nil || len(got) != 0 {
		t.Fatalf("empty wrapped list = %v, %v", got, err)
	}

	if got, err := decodeNATObject(nil); err != nil || got != nil {
		t.Fatalf("empty NAT object = %v, %v; want nil, nil", got, err)
	}
	if _, err := decodeNATObject(json.RawMessage(`not-json`)); err == nil {
		t.Fatal("invalid NAT object JSON should fail")
	}
	for _, body := range []string{
		`{"data":{"_id":"wrapped"}}`,
		`{"data":[{"_id":"first"}]}`,
		`{"_id":"plain"}`,
	} {
		got, err := decodeNATObject(json.RawMessage(body))
		if err != nil || len(got) == 0 || got["_id"] == "" {
			t.Fatalf("decodeNATObject(%s) = %v, %v", body, got, err)
		}
	}

	policy, err := natPolicyFromRaw(map[string]any{"id": "legacy", "description": "old"})
	if err != nil || policy.ID != "legacy" {
		t.Fatalf("fallback id not decoded: %+v, %v", policy, err)
	}
	if _, err := natPolicyFromRaw(map[string]any{"rule_index": "bad"}); err == nil {
		t.Fatal("invalid raw policy should fail to decode")
	}
}

func TestNATAdapterErrors(t *testing.T) {
	fail := errors.New("simulated router failure")
	client := &recordingDoClient{
		do: func(ctx context.Context, method, apiPath string, reqBody, respBody any) error {
			return fail
		},
		listNetworkErr: fail,
	}
	router := &UnifiRouter{SiteID: "default", Client: client, usesAPIKey: true}
	if _, err := router.ListNATRules(context.Background()); !errors.Is(err, fail) {
		t.Fatalf("ListNATRules error = %v, want %v", err, fail)
	}
	if _, err := router.CreateNATRule(context.Background(), &NATPolicy{}); !errors.Is(err, fail) {
		t.Fatalf("CreateNATRule error = %v, want %v", err, fail)
	}
	if _, err := router.UpdateNATRule(context.Background(), &NATPolicy{ID: "id"}, &NATPolicy{}); !errors.Is(err, fail) {
		t.Fatalf("UpdateNATRule error = %v, want %v", err, fail)
	}
	if err := router.DeleteNATRule(context.Background(), "id"); !errors.Is(err, fail) {
		t.Fatalf("DeleteNATRule error = %v, want %v", err, fail)
	}
	if _, err := router.ListWANNetworks(context.Background()); !errors.Is(err, fail) {
		t.Fatalf("ListWANNetworks error = %v, want %v", err, fail)
	}
	if _, err := router.UpdateNATRule(context.Background(), nil, &NATPolicy{}); err == nil {
		t.Fatal("UpdateNATRule without existing ID should fail")
	}
	if err := router.DeleteNATRule(context.Background(), ""); err == nil {
		t.Fatal("DeleteNATRule without ID should fail")
	}

	emptyResponse := &recordingDoClient{
		do: func(ctx context.Context, method, apiPath string, reqBody, respBody any) error {
			return nil
		},
	}
	emptyRouter := &UnifiRouter{SiteID: "default", Client: emptyResponse, usesAPIKey: true}
	created, err := emptyRouter.CreateNATRule(context.Background(), &NATPolicy{Type: "DNAT", Enabled: true})
	if err != nil || created == nil || created.ID != "" || created.Raw == nil {
		t.Fatalf("empty create response = %+v, %v; want raw policy without ID", created, err)
	}

	legacyResponse := &recordingDoClient{
		do: func(ctx context.Context, method, apiPath string, reqBody, respBody any) error {
			raw, ok := respBody.(*json.RawMessage)
			if !ok || raw == nil {
				t.Fatalf("expected raw response target for %s %s", method, apiPath)
			}
			*raw = json.RawMessage(`{"id":"legacy","type":"DNAT","enabled":true}`)
			return nil
		},
	}
	legacyRouter := &UnifiRouter{SiteID: "default", Client: legacyResponse, usesAPIKey: true}
	created, err = legacyRouter.CreateNATRule(context.Background(), &NATPolicy{Type: "DNAT", Enabled: true})
	if err != nil || created.ID != "legacy" {
		t.Fatalf("legacy create response = %+v, %v; want ID legacy", created, err)
	}
}
