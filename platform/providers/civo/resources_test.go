package civo

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/civo/civogo"

	"adhar-io/adhar/platform/types"
)

type resourceCalls struct {
	mu      sync.Mutex
	deletes []string
	volume  *civogo.VolumeConfig
	network *civogo.NetworkConfig
}

func resourceFixture(t *testing.T) (*Provider, *resourceCalls) {
	t.Helper()
	calls := &resourceCalls{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.mu.Lock()
		defer calls.mu.Unlock()
		path := r.URL.Path
		switch {
		case r.Method == http.MethodGet && path == "/v2/networks":
			_, _ = io.WriteString(w, `[{"id":"net-default","label":"default","default":true,"cidr":"192.168.0.0/24","status":"Active"},
			                        {"id":"net-1","label":"adhar-adhar-net","cidr":"192.168.1.0/24","status":"Active"}]`)
		case r.Method == http.MethodGet && path == "/v2/networks/net-default":
			_, _ = io.WriteString(w, `{"id":"net-default","label":"default","default":true}`)
		case r.Method == http.MethodGet && path == "/v2/networks/net-1":
			_, _ = io.WriteString(w, `{"id":"net-1","label":"adhar-adhar-net","cidr":"192.168.1.0/24","status":"Active"}`)
		case r.Method == http.MethodGet && path == "/v2/networks/net-gone":
			http.Error(w, `{"code":"database_network_not_found"}`, http.StatusNotFound)
		case r.Method == http.MethodPost && path == "/v2/networks":
			raw, _ := io.ReadAll(r.Body)
			calls.network = &civogo.NetworkConfig{}
			_ = json.Unmarshal(raw, calls.network)
			_, _ = io.WriteString(w, `{"id":"net-new","label":"x","result":"success"}`)
		case r.Method == http.MethodGet && path == "/v2/networks/net-new":
			_, _ = io.WriteString(w, `{"id":"net-new","label":"x","cidr":"10.20.0.0/24"}`)
		case r.Method == http.MethodGet && path == "/v2/volumes/vol-attached":
			_, _ = io.WriteString(w, `{"id":"vol-attached","name":"pvc-1","instance_id":"i-1","size_gb":20}`)
		case r.Method == http.MethodGet && path == "/v2/volumes/vol-free":
			_, _ = io.WriteString(w, `{"id":"vol-free","name":"data","size_gb":20}`)
		case r.Method == http.MethodPost && path == "/v2/volumes":
			raw, _ := io.ReadAll(r.Body)
			calls.volume = &civogo.VolumeConfig{}
			_ = json.Unmarshal(raw, calls.volume)
			_, _ = io.WriteString(w, `{"id":"vol-new","name":"x","result":"success"}`)
		case r.Method == http.MethodGet && path == "/v2/volumes/vol-new":
			_, _ = io.WriteString(w, `{"id":"vol-new","name":"data","size_gb":`+itoa(calls.volume.SizeGigabytes)+`,"status":"available"}`)
		case r.Method == http.MethodDelete:
			calls.deletes = append(calls.deletes, path)
			_, _ = io.WriteString(w, `{"result":"success"}`)
		default:
			http.Error(w, "unexpected "+r.Method+" "+path, http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	client, err := civogo.NewClientForTestingWithServer(srv)
	if err != nil {
		t.Fatal(err)
	}
	return &Provider{client: client, config: &Config{Region: "mum1"}}, calls
}

func TestCivoVolumeSizesRoundUpToWholeGigabytes(t *testing.T) {
	for in, want := range map[string]int{"100": 100, "100G": 100, "100GB": 100, "20Gi": 22, "1500M": 2, "1Ti": 1100} {
		got, err := civoVolumeGigabytes(in)
		if err != nil || got != want {
			t.Errorf("%s: %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "lots", "0", "-5G"} {
		if _, err := civoVolumeGigabytes(bad); err == nil {
			t.Errorf("%q was accepted as a volume size", bad)
		}
	}
}

// Storage is a Civo volume on a network: the one named, else the default.
func TestCreateStorageMakesAVolumeOnANetwork(t *testing.T) {
	p, calls := resourceFixture(t)
	s, err := p.CreateStorage(context.Background(), &types.StorageSpec{Size: "50Gi", Tags: map[string]string{"name": "data", "network": "net-1"}})
	if err != nil {
		t.Fatal(err)
	}
	if calls.volume.NetworkID != "net-1" || calls.volume.SizeGigabytes != 54 || calls.volume.Name != "data" {
		t.Errorf("volume request = %+v; want data, 54 GB, on net-1", calls.volume)
	}
	if s.ID != "vol-new" || s.Size != "54GB" {
		t.Errorf("storage = %+v", s)
	}
	if _, err := p.CreateStorage(context.Background(), &types.StorageSpec{Size: "10"}); err != nil {
		t.Fatal(err)
	}
	if calls.volume.NetworkID != "net-default" {
		t.Errorf("an unplaced volume went to network %q, want the default", calls.volume.NetworkID)
	}
}

// A volume in use is somebody's data: refused, not detached and deleted. A
// volume already gone is success, so a retried teardown converges.
func TestDeleteStorageRefusesAnAttachedVolume(t *testing.T) {
	p, calls := resourceFixture(t)
	if err := p.DeleteStorage(context.Background(), "vol-attached"); err == nil || !strings.Contains(err.Error(), "attached") {
		t.Errorf("deleting an attached volume: %v", err)
	}
	if err := p.DeleteStorage(context.Background(), "vol-free"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(calls.deletes, ",") != "/v2/volumes/vol-free" {
		t.Errorf("deletes = %v, want only the free volume", calls.deletes)
	}
}

// A VPC is a Civo network; the region's default network is never deleted.
func TestVPCsAreCivoNetworksAndTheDefaultStays(t *testing.T) {
	p, calls := resourceFixture(t)
	vpcs, err := p.ListVPCs(context.Background())
	if err != nil || len(vpcs) != 2 || vpcs[1].CIDR != "192.168.1.0/24" || vpcs[1].Status != "available" {
		t.Errorf("ListVPCs = %+v, %v", vpcs, err)
	}
	if err := p.DeleteVPC(context.Background(), "net-default"); err == nil {
		t.Error("the default network was deleted")
	}
	if err := p.DeleteVPC(context.Background(), "net-gone"); err != nil {
		t.Errorf("deleting a network already gone: %v", err)
	}
	if err := p.DeleteVPC(context.Background(), "net-1"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(calls.deletes, ",") != "/v2/networks/net-1" {
		t.Errorf("deletes = %v, want only net-1", calls.deletes)
	}
	v, err := p.CreateVPC(context.Background(), &types.VPCSpec{CIDR: "10.20.0.0/24"})
	if err != nil || calls.network.CIDRv4 != "10.20.0.0/24" || v.ID != "net-new" {
		t.Errorf("CreateVPC = %+v, %v (request %+v)", v, err, calls.network)
	}
}
