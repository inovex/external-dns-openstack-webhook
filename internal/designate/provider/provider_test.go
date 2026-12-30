/*
Copyright 2017 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package provider

import (
	"context"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sort"
	"sync/atomic"
	"testing"

	"github.com/gophercloud/gophercloud/v2/openstack/dns/v2/recordsets"
	"github.com/gophercloud/gophercloud/v2/openstack/dns/v2/zones"

	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/plan"
	"sigs.k8s.io/external-dns/provider"
)

var lastGeneratedDesignateID int32

func generateDesignateID() string {
	return fmt.Sprintf("id-%d", atomic.AddInt32(&lastGeneratedDesignateID, 1))
}

type fakeDesignateClient struct {
	managedZones map[string]*struct {
		zone       *zones.Zone
		recordSets map[string]*recordsets.RecordSet
	}
}

func (c fakeDesignateClient) AddZone(ctx context.Context, zone zones.Zone) string {
	if zone.ID == "" {
		zone.ID = zone.Name
	}
	c.managedZones[zone.ID] = &struct {
		zone       *zones.Zone
		recordSets map[string]*recordsets.RecordSet
	}{
		zone:       &zone,
		recordSets: make(map[string]*recordsets.RecordSet),
	}
	return zone.ID
}

func (c fakeDesignateClient) ForEachZone(ctx context.Context, filters []string, handler func(zone *zones.Zone) error) error {
	for _, zone := range c.managedZones {
		if err := handler(zone.zone); err != nil {
			return err
		}
	}
	return nil
}

func (c fakeDesignateClient) ForEachRecordSet(ctx context.Context, zoneID string, handler func(recordSet *recordsets.RecordSet) error) error {
	zone := c.managedZones[zoneID]
	if zone == nil {
		return fmt.Errorf("unknown zone %s", zoneID)
	}
	for _, recordSet := range zone.recordSets {
		if err := handler(recordSet); err != nil {
			return err
		}
	}
	return nil
}

func (c fakeDesignateClient) CreateRecordSet(ctx context.Context, zoneID string, opts recordsets.CreateOpts) (string, error) {
	zone := c.managedZones[zoneID]
	if zone == nil {
		return "", fmt.Errorf("unknown zone %s", zoneID)
	}
	rs := &recordsets.RecordSet{
		ID:          generateDesignateID(),
		ZoneID:      zoneID,
		Name:        opts.Name,
		Description: opts.Description,
		Records:     opts.Records,
		TTL:         opts.TTL,
		Type:        opts.Type,
	}
	zone.recordSets[rs.ID] = rs
	return rs.ID, nil
}

func (c fakeDesignateClient) UpdateRecordSet(ctx context.Context, zoneID, recordSetID string, opts recordsets.UpdateOpts) error {
	zone := c.managedZones[zoneID]
	if zone == nil {
		return fmt.Errorf("unknown zone %s", zoneID)
	}
	rs := zone.recordSets[recordSetID]
	if rs == nil {
		return fmt.Errorf("unknown record-set %s", recordSetID)
	}
	if opts.Description != nil {
		rs.Description = *opts.Description
	}
	rs.TTL = *opts.TTL

	rs.Records = opts.Records
	return nil
}

func (c fakeDesignateClient) DeleteRecordSet(ctx context.Context, zoneID, recordSetID string) error {
	zone := c.managedZones[zoneID]
	if zone == nil {
		return fmt.Errorf("unknown zone %s", zoneID)
	}
	delete(zone.recordSets, recordSetID)
	return nil
}

func (c fakeDesignateClient) ToProvider() provider.Provider {
	return &designateProvider{client: c}
}

func newFakeDesignateClient() *fakeDesignateClient {
	return &fakeDesignateClient{
		make(map[string]*struct {
			zone       *zones.Zone
			recordSets map[string]*recordsets.RecordSet
		}),
	}
}

func TestNewDesignateProvider(t *testing.T) {

	// This simply fakes the existence of an reachable Designate API endpoint (v2)
	tsDesignate := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{
      "versions": [
        {
          "id": "v2",
          "links": [
            {
              "href": "https://dns.fakecloud.local/v2",
              "rel": "self"
            },
            {
              "href": "https://docs.openstack.org/api-ref/dns",
              "rel": "help"
            }
          ],
          "status": "SUPPORTED",
          "updated": "2022-06-29T00:00:00Z"
        },
        {
          "id": "v2.0",
          "links": [
            {
              "href": "https://dns.fakecloud.local/v2",
              "rel": "self"
            },
            {
              "href": "https://docs.openstack.org/api-ref/dns",
              "rel": "help"
            }
          ],
          "status": "SUPPORTED",
          "updated": "2022-06-29T00:00:00Z"
        },
        {
          "id": "v2.1",
          "links": [
            {
              "href": "hhttps://dns.fakecloud.local/v2",
              "rel": "self"
            },
            {
              "href": "https://docs.openstack.org/api-ref/dns",
              "rel": "help"
            }
          ],
          "status": "CURRENT",
          "updated": "2023-01-25T00:00:00Z"
        }
		}`))
	}))
	defer tsDesignate.Close()

	// This fakes the catalog response from Keystone including the Designate endpoint
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		w.Write([]byte(`{
		  "token": {
		    "catalog": [
		      {
		        "id": "9615c2dfac3b4b19935226d4c9d4afce",
		        "name": "designate",
		        "type": "dns",
		        "endpoints": [
		          {
		            "id": "3d3cc3a273b54d0490ac43d6572e4c48",
		            "region": "RegionOne",
		            "region_id": "RegionOne",
		            "interface": "public",
		            "url": "` + tsDesignate.URL + `/v2"
		          }
		        ]
		      }
		    ]
		  }
		}`))
	}))
	defer ts.Close()

	block := &pem.Block{
		Type:  "CERTIFICATE",
		Bytes: ts.Certificate().Raw,
	}
	tmpfile, err := os.CreateTemp("", "os-test.crt")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tmpfile.Name())
	if err := pem.Encode(tmpfile, block); err != nil {
		t.Fatal(err)
	}
	if err := tmpfile.Close(); err != nil {
		t.Fatal(err)
	}

	tmpcloudsyaml, err := os.CreateTemp("", "clouds.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tmpcloudsyaml.Name())

	fmt.Fprintf(tmpcloudsyaml, `
clouds:
  unittest:
    auth:
      auth_url: %s/v3
      application_credential_id: fakefake
      application_credential_secret: fakefake
    region_name: RegionOne
    interface: public
    auth_type: v3applicationcredential`, ts.URL)

	os.Setenv("OS_CLIENT_CONFIG_FILE", tmpcloudsyaml.Name())
	os.Setenv("OS_CLOUD", "unittest")
	os.Setenv("OS_CACERT", tmpfile.Name())

	if _, err := NewDesignateProvider(endpoint.DomainFilter{}, false, true); err != nil {
		t.Fatalf("Failed to initialize Designate provider: %s", err)
	}
}

func TestDesignateRecords(t *testing.T) {
	client := newFakeDesignateClient()
	ctx := context.TODO()

	zone1ID := client.AddZone(ctx, zones.Zone{
		Name:   "somezone.test.",
		Type:   "PRIMARY",
		Status: "ACTIVE",
	})
	rs11ID, _ := client.CreateRecordSet(ctx, zone1ID, recordsets.CreateOpts{
		Name:    "www.somezone.test.",
		Type:    endpoint.RecordTypeA,
		Records: []string{"10.1.1.1"},
	})
	rs12ID, _ := client.CreateRecordSet(ctx, zone1ID, recordsets.CreateOpts{
		Name:    "www.somezone.test.",
		Type:    endpoint.RecordTypeTXT,
		Records: []string{"text1"},
	})
	client.CreateRecordSet(ctx, zone1ID, recordsets.CreateOpts{
		Name:    "xxx.somezone.test.",
		Type:    "SRV",
		Records: []string{"http://test.com:1234"},
	})
	rs14ID, _ := client.CreateRecordSet(ctx, zone1ID, recordsets.CreateOpts{
		Name:    "ftp.somezone.test.",
		Type:    endpoint.RecordTypeA,
		TTL:     120,
		Records: []string{"10.1.1.2"},
	})
	rs15ID, _ := client.CreateRecordSet(ctx, zone1ID, recordsets.CreateOpts{
		Name:    "www6.somezone.test.",
		Type:    endpoint.RecordTypeAAAA,
		Records: []string{"2001:db8::1"},
	})

	zone2ID := client.AddZone(ctx, zones.Zone{
		Name:   "anotherzone.test.",
		Type:   "PRIMARY",
		Status: "ACTIVE",
	})
	rs21ID, _ := client.CreateRecordSet(ctx, zone2ID, recordsets.CreateOpts{
		Name:    "srv.anotherzone.test.",
		Type:    endpoint.RecordTypeA,
		Records: []string{"10.2.1.1", "10.2.1.2"},
	})
	rs22ID, _ := client.CreateRecordSet(ctx, zone2ID, recordsets.CreateOpts{
		Name:    "db.anotherzone.test.",
		Type:    endpoint.RecordTypeCNAME,
		Records: []string{"sql.anotherzone.test."},
	})
	expected := []*endpoint.Endpoint{
		{
			DNSName:    "www.somezone.test",
			RecordType: endpoint.RecordTypeA,
			Targets:    endpoint.Targets{"10.1.1.1"},
			Labels: map[string]string{
				designateRecordSetID:     rs11ID,
				designateZoneID:          zone1ID,
				designateOriginalRecords: "10.1.1.1",
			},
		},
		{
			DNSName:    "www.somezone.test",
			RecordType: endpoint.RecordTypeTXT,
			Targets:    endpoint.Targets{"text1"},
			Labels: map[string]string{
				designateRecordSetID:     rs12ID,
				designateZoneID:          zone1ID,
				designateOriginalRecords: "text1",
			},
		},
		{
			DNSName:    "ftp.somezone.test",
			RecordType: endpoint.RecordTypeA,
			Targets:    endpoint.Targets{"10.1.1.2"},
			RecordTTL:  120,
			Labels: map[string]string{
				designateRecordSetID:     rs14ID,
				designateZoneID:          zone1ID,
				designateOriginalRecords: "10.1.1.2",
			},
		},
		{
			DNSName:    "www6.somezone.test",
			RecordType: endpoint.RecordTypeAAAA,
			Targets:    endpoint.Targets{"2001:db8::1"},
			Labels: map[string]string{
				designateRecordSetID:     rs15ID,
				designateZoneID:          zone1ID,
				designateOriginalRecords: "2001:db8::1",
			},
		},
		{
			DNSName:    "srv.anotherzone.test",
			RecordType: endpoint.RecordTypeA,
			Targets:    endpoint.Targets{"10.2.1.1", "10.2.1.2"},
			Labels: map[string]string{
				designateRecordSetID:     rs21ID,
				designateZoneID:          zone2ID,
				designateOriginalRecords: "10.2.1.1\00010.2.1.2",
			},
		},
		{
			DNSName:    "db.anotherzone.test",
			RecordType: endpoint.RecordTypeCNAME,
			Targets:    endpoint.Targets{"sql.anotherzone.test"},
			Labels: map[string]string{
				designateRecordSetID:     rs22ID,
				designateZoneID:          zone2ID,
				designateOriginalRecords: "sql.anotherzone.test.",
			},
		},
	}

	endpoints, err := client.ToProvider().Records(context.Background())
	if err != nil {
		t.Fatal(err)
	}
out:
	for _, ep := range endpoints {
		for i, ex := range expected {
			if reflect.DeepEqual(ep, ex) {
				expected = append(expected[:i], expected[i+1:]...)
				continue out
			}
		}
		t.Errorf("unexpected endpoint %s/%s (TTL: %d) -> %s", ep.DNSName, ep.RecordType, ep.RecordTTL, ep.Targets)
	}
	if len(expected) != 0 {
		t.Errorf("not all expected endpoints were returned. Remained: %v", expected)
	}
}

func TestDesignateCNAMEAdjustEndpoints(t *testing.T) {
	client := newFakeDesignateClient()
	ctx := context.TODO()

	zoneID := client.AddZone(ctx, zones.Zone{
		Name:   "anotherzone.test.",
		Type:   "PRIMARY",
		Status: "ACTIVE",
	})
	_, err := client.CreateRecordSet(ctx, zoneID, recordsets.CreateOpts{
		Name:    "db.anotherzone.test.",
		Type:    endpoint.RecordTypeCNAME,
		Records: []string{"sql.anotherzone.test."},
	})
	if err != nil {
		t.Fatal(err)
	}

	current, err := client.ToProvider().Records(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(current) != 1 {
		t.Fatalf("expected 1 current endpoint, got %d", len(current))
	}

	desired := &endpoint.Endpoint{
		DNSName:    current[0].DNSName,
		RecordType: endpoint.RecordTypeCNAME,
		Targets:    endpoint.Targets{"sql.anotherzone.test."},
		Labels:     map[string]string{},
	}
	adjusted, err := client.ToProvider().AdjustEndpoints([]*endpoint.Endpoint{desired})
	if err != nil {
		t.Fatal(err)
	}
	if got := adjusted[0].Targets; !reflect.DeepEqual(got, endpoint.Targets{"sql.anotherzone.test"}) {
		t.Fatalf("expected normalized CNAME target, got %v", got)
	}

	planned := (&plan.Plan{
		Current:        current,
		Desired:        adjusted,
		ManagedRecords: []string{endpoint.RecordTypeCNAME},
	}).Calculate()
	if planned.Changes.HasChanges() {
		t.Fatalf("expected no changes after CNAME normalization, got %+v", planned.Changes)
	}
}

func TestDesignatePTRRecords(t *testing.T) {
	client := newFakeDesignateClient()
	ctx := context.TODO()

	zoneID := client.AddZone(ctx, zones.Zone{
		Name:   "116.31.10.in-addr.arpa.",
		Type:   "PRIMARY",
		Status: "ACTIVE",
	})
	rsID, _ := client.CreateRecordSet(ctx, zoneID, recordsets.CreateOpts{
		Name:    "213.116.31.10.in-addr.arpa.",
		Type:    endpoint.RecordTypePTR,
		Records: []string{"gitlab.somezone.test."},
	})
	expected := &endpoint.Endpoint{
		DNSName:    "213.116.31.10.in-addr.arpa",
		RecordType: endpoint.RecordTypePTR,
		Targets:    endpoint.Targets{"gitlab.somezone.test"},
		Labels: map[string]string{
			designateRecordSetID:     rsID,
			designateZoneID:          zoneID,
			designateOriginalRecords: "gitlab.somezone.test.",
		},
	}

	endpoints, err := client.ToProvider().Records(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(endpoints) != 1 || !reflect.DeepEqual(endpoints[0], expected) {
		t.Errorf("expected %v, got %v", expected, endpoints)
	}
}

func TestDesignatePTRAdjustEndpoints(t *testing.T) {
	client := newFakeDesignateClient()
	ctx := context.TODO()

	zoneID := client.AddZone(ctx, zones.Zone{
		Name:   "116.31.10.in-addr.arpa.",
		Type:   "PRIMARY",
		Status: "ACTIVE",
	})
	_, err := client.CreateRecordSet(ctx, zoneID, recordsets.CreateOpts{
		Name:    "213.116.31.10.in-addr.arpa.",
		Type:    endpoint.RecordTypePTR,
		Records: []string{"gitlab.somezone.test."},
	})
	if err != nil {
		t.Fatal(err)
	}

	current, err := client.ToProvider().Records(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(current) != 1 {
		t.Fatalf("expected 1 current endpoint, got %d", len(current))
	}

	desired := &endpoint.Endpoint{
		DNSName:    current[0].DNSName,
		RecordType: endpoint.RecordTypePTR,
		Targets:    endpoint.Targets{"gitlab.somezone.test."},
		Labels:     map[string]string{},
	}
	adjusted, err := client.ToProvider().AdjustEndpoints([]*endpoint.Endpoint{desired})
	if err != nil {
		t.Fatal(err)
	}
	if got := adjusted[0].Targets; !reflect.DeepEqual(got, endpoint.Targets{"gitlab.somezone.test"}) {
		t.Fatalf("expected normalized PTR target, got %v", got)
	}

	planned := (&plan.Plan{
		Current:        current,
		Desired:        adjusted,
		ManagedRecords: []string{endpoint.RecordTypePTR},
	}).Calculate()
	if planned.Changes.HasChanges() {
		t.Fatalf("expected no changes after PTR normalization, got %+v", planned.Changes)
	}
}

func TestDesignateCreatePTRRecord(t *testing.T) {
	for _, target := range []string{"gitlab.somezone.test", "gitlab.somezone.test."} {
		t.Run(target, func(t *testing.T) {
			client := newFakeDesignateClient()
			ctx := context.TODO()

			zoneID := client.AddZone(ctx, zones.Zone{
				Name:   "116.31.10.in-addr.arpa.",
				Type:   "PRIMARY",
				Status: "ACTIVE",
			})
			endpoints := []*endpoint.Endpoint{
				{
					DNSName:    "213.116.31.10.in-addr.arpa",
					RecordType: endpoint.RecordTypePTR,
					Targets:    endpoint.Targets{target},
					Labels:     map[string]string{},
				},
			}

			err := client.ToProvider().ApplyChanges(ctx, &plan.Changes{Create: endpoints})
			if err != nil {
				t.Fatal(err)
			}

			var got []*recordsets.RecordSet
			client.ForEachRecordSet(ctx, zoneID, func(recordSet *recordsets.RecordSet) error {
				got = append(got, recordSet)
				return nil
			})
			if len(got) != 1 {
				t.Fatalf("expected 1 record-set, got %d", len(got))
			}
			if got[0].Name != "213.116.31.10.in-addr.arpa." || got[0].Type != endpoint.RecordTypePTR ||
				!reflect.DeepEqual(got[0].Records, []string{"gitlab.somezone.test."}) {
				t.Errorf("unexpected record-set %s/%s -> %v", got[0].Name, got[0].Type, got[0].Records)
			}
		})
	}
}

func TestDesignateCreateRecords(t *testing.T) {
	client := newFakeDesignateClient()
	testDesignateCreateRecords(t, client)
}

func testDesignateCreateRecords(t *testing.T, client *fakeDesignateClient) []*recordsets.RecordSet {
	ctx := context.TODO()
	for i, zoneName := range []string{"somezone.test.", "anotherzone.test."} {
		client.AddZone(ctx, zones.Zone{
			ID:     fmt.Sprintf("zone-%d", i+1),
			Name:   zoneName,
			Type:   "PRIMARY",
			Status: "ACTIVE",
		})
	}

	_, err := client.CreateRecordSet(ctx, "zone-1", recordsets.CreateOpts{
		Name:        "www.somezone.test.",
		Description: "",
		Records:     []string{"foo"},
		TTL:         60,
		Type:        endpoint.RecordTypeTXT,
	})

	if err != nil {
		t.Fatal("failed to prefill records")
	}

	endpoints := []*endpoint.Endpoint{
		{
			DNSName:    "www.somezone.test",
			RecordType: endpoint.RecordTypeA,
			Targets:    endpoint.Targets{"10.1.1.1"},
			Labels:     map[string]string{},
		},
		{
			DNSName:    "www.somezone.test",
			RecordType: endpoint.RecordTypeTXT,
			Targets:    endpoint.Targets{"text1"},
			Labels:     map[string]string{},
		},
		{
			DNSName:    "ftp.somezone.test",
			RecordType: endpoint.RecordTypeA,
			Targets:    endpoint.Targets{"10.1.1.2"},
			RecordTTL:  120,
			Labels:     map[string]string{},
		},
		{
			DNSName:    "srv.anotherzone.test",
			RecordType: endpoint.RecordTypeA,
			Targets:    endpoint.Targets{"10.2.1.1"},
			Labels:     map[string]string{},
		},
		{
			DNSName:    "srv.anotherzone.test",
			RecordType: endpoint.RecordTypeA,
			Targets:    endpoint.Targets{"10.2.1.2"},
			Labels:     map[string]string{},
		},
		{
			DNSName:    "db.anotherzone.test",
			RecordType: endpoint.RecordTypeCNAME,
			Targets:    endpoint.Targets{"sql.anotherzone.test"},
			Labels:     map[string]string{},
		},
	}
	expected := []*recordsets.RecordSet{
		{
			Name:    "www.somezone.test.",
			Type:    endpoint.RecordTypeA,
			Records: []string{"10.1.1.1"},
			ZoneID:  "zone-1",
		},
		{
			Name:    "www.somezone.test.",
			Type:    endpoint.RecordTypeTXT,
			Records: []string{"text1"},
			ZoneID:  "zone-1",
		},
		{
			Name:    "ftp.somezone.test.",
			Type:    endpoint.RecordTypeA,
			Records: []string{"10.1.1.2"},
			TTL:     120,
			ZoneID:  "zone-1",
		},
		{
			Name:    "srv.anotherzone.test.",
			Type:    endpoint.RecordTypeA,
			Records: []string{"10.2.1.1", "10.2.1.2"},
			ZoneID:  "zone-2",
		},
		{
			Name:    "db.anotherzone.test.",
			Type:    endpoint.RecordTypeCNAME,
			Records: []string{"sql.anotherzone.test."},
			ZoneID:  "zone-2",
		},
	}
	expectedCopy := make([]*recordsets.RecordSet, len(expected))
	copy(expectedCopy, expected)

	err = client.ToProvider().ApplyChanges(context.Background(), &plan.Changes{Create: endpoints})
	if err != nil {
		t.Fatal(err)
	}

	client.ForEachZone(ctx, nil, func(zone *zones.Zone) error {
		client.ForEachRecordSet(ctx, zone.ID, func(recordSet *recordsets.RecordSet) error {
			id := recordSet.ID
			recordSet.ID = ""
			for i, ex := range expected {
				sort.Strings(recordSet.Records)
				if reflect.DeepEqual(ex, recordSet) {
					ex.ID = id
					recordSet.ID = id
					expected = append(expected[:i], expected[i+1:]...)
					return nil
				}
			}
			t.Errorf("unexpected record-set %s/%s -> %v", recordSet.Name, recordSet.Type, recordSet.Records)
			return nil
		})
		return nil
	})

	if len(expected) != 0 {
		t.Errorf("not all expected record-sets were created. Remained: %v", expected)
	}
	return expectedCopy
}

func TestDesignateUpdateRecords(t *testing.T) {
	client := newFakeDesignateClient()
	testDesignateUpdateRecords(t, client)
}

func testDesignateUpdateRecords(t *testing.T, client *fakeDesignateClient) []*recordsets.RecordSet {
	expected := testDesignateCreateRecords(t, client)
	ctx := context.TODO()

	updatesOld := []*endpoint.Endpoint{
		{
			DNSName:    "ftp.somezone.test",
			RecordType: endpoint.RecordTypeA,
			Targets:    endpoint.Targets{"10.1.1.2"},
			RecordTTL:  120,
			Labels: map[string]string{
				designateZoneID:          "zone-1",
				designateRecordSetID:     expected[2].ID,
				designateOriginalRecords: "10.1.1.2",
			},
		},
		{
			DNSName:    "srv.anotherzone.test.",
			RecordType: endpoint.RecordTypeA,
			Targets:    endpoint.Targets{"10.2.1.2"},
			Labels: map[string]string{
				designateZoneID:          "zone-2",
				designateRecordSetID:     expected[3].ID,
				designateOriginalRecords: "10.2.1.1\00010.2.1.2",
			},
		},
	}
	updatesNew := []*endpoint.Endpoint{
		{
			DNSName:    "ftp.somezone.test",
			RecordType: endpoint.RecordTypeA,
			Targets:    endpoint.Targets{"10.3.3.1"},
			RecordTTL:  60,
			Labels: map[string]string{
				designateZoneID:          "zone-1",
				designateRecordSetID:     expected[2].ID,
				designateOriginalRecords: "10.1.1.2",
			},
		},
		{
			DNSName:    "srv.anotherzone.test.",
			RecordType: endpoint.RecordTypeA,
			Targets:    endpoint.Targets{"10.3.3.2"},
			Labels: map[string]string{
				designateZoneID:          "zone-2",
				designateRecordSetID:     expected[3].ID,
				designateOriginalRecords: "10.2.1.1\00010.2.1.2",
			},
		},
	}
	expectedCopy := make([]*recordsets.RecordSet, len(expected))
	copy(expectedCopy, expected)

	expected[2].Records = []string{"10.3.3.1"}
	expected[2].TTL = 60
	expected[3].Records = []string{"10.2.1.1", "10.3.3.2"}

	err := client.ToProvider().ApplyChanges(context.Background(), &plan.Changes{UpdateOld: updatesOld, UpdateNew: updatesNew})
	if err != nil {
		t.Fatal(err)
	}

	client.ForEachZone(ctx, nil, func(zone *zones.Zone) error {
		client.ForEachRecordSet(ctx, zone.ID, func(recordSet *recordsets.RecordSet) error {
			for i, ex := range expected {
				sort.Strings(recordSet.Records)
				if reflect.DeepEqual(ex, recordSet) {
					expected = append(expected[:i], expected[i+1:]...)
					return nil
				}
			}
			t.Errorf("unexpected record-set %s/%s -> %v", recordSet.Name, recordSet.Type, recordSet.Records)
			return nil
		})
		return nil
	})

	if len(expected) != 0 {
		t.Errorf("not all expected record-sets were updated. Remained: %v", expected)
	}
	return expectedCopy
}

func TestDesignateDeleteRecords(t *testing.T) {
	client := newFakeDesignateClient()
	testDesignateDeleteRecords(t, client)
}

func testDesignateDeleteRecords(t *testing.T, client *fakeDesignateClient) {
	expected := testDesignateUpdateRecords(t, client)
	ctx := context.TODO()

	deletes := []*endpoint.Endpoint{
		{
			DNSName:    "www.somezone.test.",
			RecordType: endpoint.RecordTypeA,
			Targets:    endpoint.Targets{"10.1.1.1"},
			Labels: map[string]string{
				designateZoneID:          "zone-1",
				designateRecordSetID:     expected[0].ID,
				designateOriginalRecords: "10.1.1.1",
			},
		},
		{
			DNSName:    "srv.anotherzone.test.",
			RecordType: endpoint.RecordTypeA,
			Targets:    endpoint.Targets{"10.2.1.1"},
			Labels: map[string]string{
				designateZoneID:          "zone-2",
				designateRecordSetID:     expected[3].ID,
				designateOriginalRecords: "10.2.1.1\00010.3.3.2",
			},
		},
	}
	expected[3].Records = []string{"10.3.3.2"}
	expected = expected[1:]

	err := client.ToProvider().ApplyChanges(context.Background(), &plan.Changes{Delete: deletes})
	if err != nil {
		t.Fatal(err)
	}

	client.ForEachZone(ctx, nil, func(zone *zones.Zone) error {
		client.ForEachRecordSet(ctx, zone.ID, func(recordSet *recordsets.RecordSet) error {
			for i, ex := range expected {
				sort.Strings(recordSet.Records)
				if reflect.DeepEqual(ex, recordSet) {
					expected = append(expected[:i], expected[i+1:]...)
					return nil
				}
			}
			t.Errorf("unexpected record-set %s/%s -> %v", recordSet.Name, recordSet.Type, recordSet.Records)
			return nil
		})
		return nil
	})

	if len(expected) != 0 {
		t.Errorf("not all expected record-sets were deleted. Remained: %v", expected)
	}
}

func TestGetHostZoneID(t *testing.T) {
	tests := []struct {
		name     string
		zones    []string
		hostname string
		want     string
	}{
		{
			name:     "no zone",
			zones:    []string{},
			hostname: "somezone.test.",
			want:     "",
		},
		{
			name:     "one mismatched zone",
			zones:    []string{"foo.com."},
			hostname: "somezone.test.",
			want:     "",
		},
		{
			name:     "one matching zone",
			zones:    []string{"somezone.test."},
			hostname: "somezone.test.",
			want:     "somezone.test.",
		},
		{
			name:     "one matching zone, multiple mismatched ones",
			zones:    []string{"somezone.test.", "foo.com.", "bar.com."},
			hostname: "somezone.test.",
			want:     "somezone.test.",
		},
		{
			name:     "should use longer of two matching zones",
			zones:    []string{"somezone.test.", "test.somezone.test."},
			hostname: "foo.test.somezone.test.",
			want:     "test.somezone.test.",
		},
		{
			name:     "should not match on suffix",
			zones:    []string{"somezone.test.", "test.somezone.test."},
			hostname: "first-test.somezone.test.",
			want:     "somezone.test.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			zoneMap := map[string]string{}
			for _, zone := range tt.zones {
				zoneMap[zone] = zone
			}
			got := getHostZoneID(tt.hostname, zoneMap)
			if got != tt.want {
				t.Errorf("got=%s, want=%s for hostname=%s and zones=%s", got, tt.want, tt.hostname, tt.zones)
			}
		})
	}
}

func TestCanonicalizeDomainNames(t *testing.T) {
	tests := []struct {
		name    string
		domains []string
		want    []string
	}{
		{
			name:    "appends missing trailing dot",
			domains: []string{"somezone.test"},
			want:    []string{"somezone.test."},
		},
		{
			name:    "keeps existing trailing dot",
			domains: []string{"somezone.test."},
			want:    []string{"somezone.test."},
		},
		{
			name:    "lowercases names",
			domains: []string{"SomeZone.Test", "OTHER.Test."},
			want:    []string{"somezone.test.", "other.test."},
		},
		{
			name:    "mixed targets keep order",
			domains: []string{"B.Test", "a.test.", "C.TEST"},
			want:    []string{"b.test.", "a.test.", "c.test."},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := canonicalizeDomainNames(tt.domains)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("canonicalizeDomainNames(%q) = %q, want %q", tt.domains, got, tt.want)
			}
		})
	}
}
