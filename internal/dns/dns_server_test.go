package dns

import "testing"

// A wildcard record answers names more than one label deep, as the
// per-user web hosts <space>.<user>.<wildcard domain> are.
func TestWildcardAnswersDeeperNames(t *testing.T) {
	s, err := NewDNSServer(DNSServerConfig{Records: []string{"A|*.knot.internal|10.0.0.1|300"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"alice--web.knot.internal", "web.alice.knot.internal", "web--8080.alice.knot.internal."} {
		records := s.findRecords(name, "A")
		if len(records) != 1 || records[0].Target != "10.0.0.1" {
			t.Errorf("%s: %+v", name, records)
		}
	}
	if records := s.findRecords("knot.internal.evil", "A"); len(records) != 0 {
		t.Errorf("a name outside the zone was answered: %+v", records)
	}
}
