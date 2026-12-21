package utils

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"unifi-port-forward/pkg/ports"
	"unifi-port-forward/pkg/routers"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const testAnnotation = "unifi-port-forward.fiskhe.st/mapping"

func serviceWithPorts(annotation string, servicePorts ...v1.ServicePort) *v1.Service {
	return &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-service",
			Namespace:   "default",
			Annotations: map[string]string{testAnnotation: annotation},
		},
		Spec: v1.ServiceSpec{
			Type:  v1.ServiceTypeLoadBalancer,
			Ports: servicePorts,
		},
	}
}

func tcpPort(name string, port int32) v1.ServicePort {
	return v1.ServicePort{Name: name, Port: port, Protocol: v1.ProtocolTCP}
}

func TestParsePortMappingAnnotation(t *testing.T) {
	tests := []struct {
		name       string
		annotation string
		want       map[string]string // port name -> external spec ("" when defaulted from the service)
		wantErr    bool
	}{
		{
			name:       "single port mapping",
			annotation: "8888:http",
			want:       map[string]string{"http": "8888"},
		},
		{
			name:       "bare port name defaults to the service port",
			annotation: "http",
			want:       map[string]string{"http": ""},
		},
		{
			name:       "range mapping",
			annotation: "8000-8100:game",
			want:       map[string]string{"game": "8000-8100"},
		},
		{
			name:       "several mappings",
			annotation: "80:http,443:https,8000-8100:game",
			want:       map[string]string{"http": "80", "https": "443", "game": "8000-8100"},
		},
		{
			name:       "repeated port name coalesces into a list",
			annotation: "80:https,443:https",
			want:       map[string]string{"https": "80,443"},
		},
		{
			name:       "repeated port name coalesces range and port",
			annotation: "8000-8100:game,9000:game",
			want:       map[string]string{"game": "8000-8100,9000"},
		},

		{name: "invalid port", annotation: "notaport:http", wantErr: true},
		{name: "port out of range", annotation: "70000:http", wantErr: true},
		{name: "inverted range", annotation: "8100-8000:http", wantErr: true},
		{name: "too many colons", annotation: "80:http:extra", wantErr: true},
		{name: "only separators", annotation: " , ", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mappings, err := parsePortMappingAnnotation(tt.annotation)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parsePortMappingAnnotation(%q) = %v, want error", tt.annotation, mappings)
				}
				return
			}
			if err != nil {
				t.Fatalf("parsePortMappingAnnotation(%q) returned error: %v", tt.annotation, err)
			}

			if len(mappings) != len(tt.want) {
				t.Fatalf("got %d mappings, want %d: %+v", len(mappings), len(tt.want), mappings)
			}
			for _, mapping := range mappings {
				want, ok := tt.want[mapping.PortName]
				if !ok {
					t.Errorf("unexpected mapping for port name %q", mapping.PortName)
					continue
				}
				if got := mapping.ExternalPorts.String(); got != want {
					t.Errorf("port %q external spec = %q, want %q", mapping.PortName, got, want)
				}
			}
		})
	}
}

func buildAndReservePortConfigs(service *v1.Service, destIP, annotationKey string) ([]routers.PortConfig, error) {
	configs, err := BuildPortConfigs(service, destIP, annotationKey)
	if err != nil {
		return nil, err
	}
	serviceKey := fmt.Sprintf("%s/%s", service.Namespace, service.Name)
	if err := ReservePorts(configs, serviceKey); err != nil {
		return nil, err
	}
	return configs, nil
}

func TestBuildPortConfigsPortSpecs(t *testing.T) {
	tests := []struct {
		name        string
		annotation  string
		servicePort v1.ServicePort
		want        []string // "dst/fwd" per config, in order
	}{
		{
			name:        "single external port forwards to the service port",
			annotation:  "8888:http",
			servicePort: tcpPort("http", 1234),
			want:        []string{"8888/1234"},
		},
		{
			name:        "bare name uses the service port on both ends",
			annotation:  "http",
			servicePort: tcpPort("http", 3000),
			want:        []string{"3000/3000"},
		},
		{
			name:        "range forwards to one rule per destination port",
			annotation:  "8000-8002:game",
			servicePort: tcpPort("game", 8000),
			want:        []string{"8000/8000", "8001/8001", "8002/8002"},
		},
		{
			name:        "range is offset onto a different service port",
			annotation:  "9000-9001:game",
			servicePort: tcpPort("game", 30000),
			want:        []string{"9000/30000", "9001/30001"},
		},
		{
			name:        "list collapses onto the single service port",
			annotation:  "80:https,443:https",
			servicePort: tcpPort("https", 8443),
			want:        []string{"80,443/8443"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ClearPortConflictTracking()

			service := serviceWithPorts(tt.annotation, tt.servicePort)
			configs, err := buildAndReservePortConfigs(service, "192.168.1.50", testAnnotation)
			if err != nil {
				t.Fatalf("buildAndReservePortConfigs returned error: %v", err)
			}
			if len(configs) != len(tt.want) {
				t.Fatalf("got %d configs, want %d: %+v", len(configs), len(tt.want), configs)
			}

			for i, want := range tt.want {
				if got := configs[i].DstPort.String() + "/" + configs[i].FwdPort.String(); got != want {
					t.Errorf("config %d ports = %q, want %q", i, got, want)
				}
				wantName := "default/test-service:" + tt.servicePort.Name
				if len(tt.want) > 1 {
					wantName += ":" + configs[i].DstPort.String()
				}
				if configs[i].Name != wantName {
					t.Errorf("config %d name = %q, want %q", i, configs[i].Name, wantName)
				}
			}
		})
	}
}

func nodePortService(annotation string, servicePorts ...v1.ServicePort) *v1.Service {
	service := serviceWithPorts(annotation, servicePorts...)
	service.Spec.Type = v1.ServiceTypeNodePort
	return service
}

func TestBuildPortConfigsNodePortForwardsToNodePort(t *testing.T) {
	tests := []struct {
		name        string
		annotation  string
		servicePort v1.ServicePort
		wantDst     string
		wantFwd     string
	}{
		{
			name:        "single external port forwards to the nodePort",
			annotation:  "8080:http",
			servicePort: v1.ServicePort{Name: "http", Port: 80, NodePort: 31234, Protocol: v1.ProtocolTCP},
			wantDst:     "8080",
			wantFwd:     "31234",
		},
		{
			name:        "bare name uses the service port externally, nodePort internally",
			annotation:  "http",
			servicePort: v1.ServicePort{Name: "http", Port: 80, NodePort: 31234, Protocol: v1.ProtocolTCP},
			wantDst:     "80",
			wantFwd:     "31234",
		},
		{
			// nodePorts are allocated one at a time and are not contiguous, so a
			// range must not be offset onto nodePort..nodePort+N.
			name:        "range collapses onto the single nodePort",
			annotation:  "27015-27020:game",
			servicePort: v1.ServicePort{Name: "game", Port: 27015, NodePort: 31234, Protocol: v1.ProtocolUDP},
			wantDst:     "27015-27020",
			wantFwd:     "31234",
		},
		{
			name:        "list collapses onto the single nodePort",
			annotation:  "80:web,443:web",
			servicePort: v1.ServicePort{Name: "web", Port: 8080, NodePort: 31500, Protocol: v1.ProtocolTCP},
			wantDst:     "80,443",
			wantFwd:     "31500",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ClearPortConflictTracking()

			service := nodePortService(tt.annotation, tt.servicePort)
			configs, err := buildAndReservePortConfigs(service, "192.168.1.21", testAnnotation)
			if err != nil {
				t.Fatalf("buildAndReservePortConfigs returned error: %v", err)
			}
			if len(configs) != 1 {
				t.Fatalf("got %d configs, want 1: %+v", len(configs), configs)
			}

			if got := configs[0].DstPort.String(); got != tt.wantDst {
				t.Errorf("DstPort = %q, want %q", got, tt.wantDst)
			}
			if got := configs[0].FwdPort.String(); got != tt.wantFwd {
				t.Errorf("FwdPort = %q, want %q", got, tt.wantFwd)
			}
		})
	}
}

func TestBuildPortConfigsNodePortWithoutAllocatedNodePort(t *testing.T) {
	ClearPortConflictTracking()

	service := nodePortService("8080:http", v1.ServicePort{Name: "http", Port: 80, Protocol: v1.ProtocolTCP})
	if _, err := buildAndReservePortConfigs(service, "192.168.1.21", testAnnotation); err == nil {
		t.Error("expected an error when the nodePort has not been allocated yet")
	}
}

func TestBuildPortConfigsRangeRunningPastMaxPort(t *testing.T) {
	ClearPortConflictTracking()

	// 10 external ports starting at service port 65530 would need port 65539.
	service := serviceWithPorts("8000-8009:game", tcpPort("game", 65530))
	if _, err := buildAndReservePortConfigs(service, "192.168.1.50", testAnnotation); err == nil {
		t.Error("expected an error when the forward range runs past the maximum port")
	}
}

func TestBuildPortConfigsRejectsOverlappingExternalPorts(t *testing.T) {
	ClearPortConflictTracking()

	service := serviceWithPorts(
		"8000-8100:game,8050:admin",
		tcpPort("game", 8000),
		tcpPort("admin", 9000),
	)

	if _, err := buildAndReservePortConfigs(service, "192.168.1.50", testAnnotation); err == nil {
		t.Error("expected an error when two mappings claim overlapping external ports")
	}
}

func TestReservePortsMarksEveryPortInRange(t *testing.T) {
	ClearPortConflictTracking()

	service := serviceWithPorts("8000-8100:game", tcpPort("game", 8000))
	if _, err := buildAndReservePortConfigs(service, "192.168.1.50", testAnnotation); err != nil {
		t.Fatalf("buildAndReservePortConfigs returned error: %v", err)
	}

	// A different service asking for a port inside the range must be rejected.
	if err := CheckPortConflict(ports.FromPort(8050), "other/service"); err == nil {
		t.Error("expected a conflict for a port inside an already claimed range")
	}
	// A port outside the range is still free.
	if err := CheckPortConflict(ports.FromPort(8101), "other/service"); err != nil {
		t.Errorf("expected no conflict outside the claimed range, got: %v", err)
	}
	// The claiming service itself sees no conflict.
	if err := CheckPortConflict(ports.FromPort(8050), "default/test-service"); err != nil {
		t.Errorf("expected no conflict for the owning service, got: %v", err)
	}
}

func TestReservePortsConcurrentClaim(t *testing.T) {
	ClearPortConflictTracking()

	configs := []routers.PortConfig{{DstPort: ports.MustParse("18080")}}
	const contenders = 20
	start := make(chan struct{})
	var wg sync.WaitGroup
	var wins atomic.Int32

	for i := range contenders {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			if err := ReservePorts(configs, fmt.Sprintf("default/service-%d", i)); err == nil {
				wins.Add(1)
			}
		}(i)
	}

	close(start)
	wg.Wait()

	if got := wins.Load(); got != 1 {
		t.Fatalf("successful reservations = %d, want 1", got)
	}
}

func TestReservePortsAtomicOnConflict(t *testing.T) {
	ClearPortConflictTracking()

	if err := ReservePorts([]routers.PortConfig{{DstPort: ports.MustParse("9000")}}, "default/other"); err != nil {
		t.Fatalf("seed reservation failed: %v", err)
	}

	configs := []routers.PortConfig{
		{DstPort: ports.MustParse("9001")},
		{DstPort: ports.MustParse("9000")},
	}
	if err := ReservePorts(configs, "default/new"); err == nil {
		t.Fatal("expected reservation to fail on conflicting port")
	}

	if err := CheckPortConflict(ports.MustParse("9001"), "default/other"); err != nil {
		t.Fatalf("failed reservation leaked port 9001: %v", err)
	}
}

func TestExternalPortClaims(t *testing.T) {
	ClearPortConflictTracking()

	service := serviceWithPorts("8000-8001:game,443:https",
		v1.ServicePort{Name: "game", Port: 30000, Protocol: v1.ProtocolTCP},
		v1.ServicePort{Name: "https", Port: 443, Protocol: v1.ProtocolUDP},
	)
	claims, err := ExternalPortClaims(service, testAnnotation)
	if err != nil {
		t.Fatalf("ExternalPortClaims returned error: %v", err)
	}
	if len(claims) != 2 {
		t.Fatalf("got %d claims, want 2: %+v", len(claims), claims)
	}
	if claims[0].Ports.String() != "8000-8001" || claims[0].Protocol != "tcp" {
		t.Errorf("claim 0 = %+v, want 8000-8001/tcp", claims[0])
	}
	if claims[1].Ports.String() != "443" || claims[1].Protocol != "udp" {
		t.Errorf("claim 1 = %+v, want 443/udp", claims[1])
	}

	// A NodePort without an allocated nodePort still claims its external port.
	service.Spec.Type = v1.ServiceTypeNodePort
	claims, err = ExternalPortClaims(service, testAnnotation)
	if err != nil || len(claims) != 2 {
		t.Fatalf("NodePort claims = %+v, err = %v", claims, err)
	}

	if _, err := ExternalPortClaims(service, "missing"); err == nil {
		t.Fatal("expected error for missing annotation")
	}
}

func TestReservePortsTracksProtocolsIndependently(t *testing.T) {
	ClearPortConflictTracking()

	if err := ReservePorts([]routers.PortConfig{{DstPort: ports.MustParse("18080"), Protocol: "tcp"}}, "default/tcp-svc"); err != nil {
		t.Fatalf("tcp reservation failed: %v", err)
	}
	if err := ReservePorts([]routers.PortConfig{{DstPort: ports.MustParse("18080"), Protocol: "udp"}}, "default/udp-svc"); err != nil {
		t.Fatalf("udp reservation on same port should be allowed: %v", err)
	}
	if err := ReservePorts([]routers.PortConfig{{DstPort: ports.MustParse("18080"), Protocol: "tcp"}}, "default/other"); err == nil {
		t.Fatal("expected tcp conflict on already claimed port")
	}
}

func TestReplacePortClaimsPrunesStalePorts(t *testing.T) {
	ClearPortConflictTracking()

	if err := ReservePorts([]routers.PortConfig{
		{DstPort: ports.MustParse("18100"), Protocol: "tcp"},
	}, "default/svc"); err != nil {
		t.Fatal(err)
	}
	if !HasReservedPorts("default/svc") {
		t.Fatal("expected reserved ports")
	}
	if err := ReplacePortClaims([]routers.PortConfig{
		{DstPort: ports.MustParse("18101"), Protocol: "tcp"},
	}, "default/svc"); err != nil {
		t.Fatal(err)
	}
	if err := CheckPortConflict(ports.MustParse("18100"), "default/other"); err != nil {
		t.Fatalf("stale claim was not pruned: %v", err)
	}
	if err := ReservePorts([]routers.PortConfig{{DstPort: ports.MustParse("18101"), Protocol: "tcp"}}, "default/other"); err == nil {
		t.Fatal("replacement claim was not retained")
	}
}

func TestReplacePortClaimsAtomicOnConflict(t *testing.T) {
	ClearPortConflictTracking()

	if err := ReservePorts([]routers.PortConfig{{DstPort: ports.MustParse("18200"), Protocol: "tcp"}}, "default/other"); err != nil {
		t.Fatal(err)
	}
	if err := ReplacePortClaims([]routers.PortConfig{{DstPort: ports.MustParse("18200"), Protocol: "tcp"}}, "default/new"); err == nil {
		t.Fatal("expected conflict")
	}
}

func TestBuildPortConfigsErrorsAndGetLBIP(t *testing.T) {
	ClearPortConflictTracking()
	noAnnotation := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "default"},
		Spec:       v1.ServiceSpec{Ports: []v1.ServicePort{tcpPort("http", 80)}},
	}
	if _, err := BuildPortConfigs(noAnnotation, "192.168.1.50", testAnnotation); err == nil || !strings.Contains(err.Error(), "no port annotation found") {
		t.Fatalf("missing annotation error = %v", err)
	}
	invalid := serviceWithPorts("not-a-port:http", tcpPort("http", 80))
	if _, err := BuildPortConfigs(invalid, "192.168.1.50", testAnnotation); err == nil || !strings.Contains(err.Error(), "invalid external port") {
		t.Fatalf("invalid annotation error = %v", err)
	}
	missingPort := serviceWithPorts("8080:missing", tcpPort("http", 80))
	if _, err := BuildPortConfigs(missingPort, "192.168.1.50", testAnnotation); err == nil || !strings.Contains(err.Error(), "non-existent port") {
		t.Fatalf("missing port error = %v", err)
	}
	withIP := &v1.Service{Status: v1.ServiceStatus{LoadBalancer: v1.LoadBalancerStatus{Ingress: []v1.LoadBalancerIngress{{IP: "192.168.1.100"}}}}}
	if got := GetLBIP(withIP); got != "192.168.1.100" {
		t.Fatalf("GetLBIP = %q", got)
	}
	if got := GetLBIP(&v1.Service{}); got != "" {
		t.Fatalf("GetLBIP empty = %q", got)
	}
}
