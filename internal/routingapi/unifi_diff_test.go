package routingapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"surge-controller/internal/bgp"
	"surge-controller/internal/config"
)

func TestUniFiInterceptionUpdatePreservesUnchangedIDs(t *testing.T) {
	var mu sync.Mutex
	rows := map[string]map[string]any{}
	sequence := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case "GET":
			list := []map[string]any{}
			for _, row := range rows {
				list = append(list, row)
			}
			if strings.Contains(r.URL.Path, "/integration/") {
				_ = json.NewEncoder(w).Encode(list)
			} else {
				_ = json.NewEncoder(w).Encode(map[string]any{"data": list})
			}
		case "DELETE":
			parts := strings.Split(r.URL.Path, "/")
			delete(rows, parts[len(parts)-1])
			_, _ = w.Write([]byte(`{}`))
		case "POST":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			prefix, _ := body["static-route_network"].(string)
			if prefix == "" {
				prefix, _ = body["network"].(string)
			}
			hop, _ := body["static-route_nexthop"].(string)
			if hop == "" {
				hop, _ = body["nextHop"].(string)
			}
			sequence++
			id := fmt.Sprint(sequence)
			rows[id] = map[string]any{"_id": id, "routeId": id, "name": body["name"], "static-route_network": prefix, "network": prefix, "static-route_nexthop": hop, "nextHop": hop}
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer server.Close()
	m, err := New(config.RoutingAPI{Preset: "unifi", BaseURL: server.URL, HeaderValue: "test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	a := bgp.Advertisement{Kind: "dns-interception", Prefix: "8.8.8.8/32", NextHop: "192.0.2.2"}
	b := bgp.Advertisement{Kind: "dns-interception", Prefix: "1.1.1.1/32", NextHop: "192.0.2.2"}
	c := bgp.Advertisement{Kind: "dns-interception", Prefix: "9.9.9.9/32", NextHop: "192.0.2.2"}
	if err := m.Reconcile(ctx, []bgp.Advertisement{a, b}); err != nil {
		t.Fatal(err)
	}
	ids := func() map[string]string {
		mu.Lock()
		defer mu.Unlock()
		out := map[string]string{}
		for id, row := range rows {
			out[row["name"].(string)] = id
		}
		return out
	}
	before := ids()
	if err := m.Reconcile(ctx, []bgp.Advertisement{a, c}); err != nil {
		t.Fatal(err)
	}
	after := ids()
	if len(after) != 2 || after[RouteName(a.Kind, a.Prefix)] != before[RouteName(a.Kind, a.Prefix)] || after[RouteName(b.Kind, b.Prefix)] != "" || after[RouteName(c.Kind, c.Prefix)] == "" {
		t.Fatalf("before=%v after=%v", before, after)
	}
}
