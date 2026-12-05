package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	agentv1 "github.com/swissmarley/tupac/api/gen/agent/v1"
	"github.com/swissmarley/tupac/internal/logging"
)

func TestConfigureAppliesMounts(t *testing.T) {
	s := NewServer(logging.Discard())
	s.SetHostname = func(string) error { return nil }
	var got []*agentv1.ShareMount
	var rosetta string
	s.ApplyMounts = func(m []*agentv1.ShareMount, r string) error { got, rosetta = m, r; return nil }
	req := &agentv1.ConfigureRequest{
		Hostname:   "sb1",
		Mounts:     []*agentv1.ShareMount{{Tag: "tupac0", Target: "/data", ReadOnly: true}},
		RosettaTag: "rosetta",
	}
	res, err := s.Configure(context.Background(), req)
	if err != nil || !res.MountsApplied {
		t.Fatalf("configure: %+v %v", res, err)
	}
	if len(got) != 1 || got[0].Target != "/data" || !got[0].ReadOnly || rosetta != "rosetta" {
		t.Fatalf("mounts not passed on: %v %q", got, rosetta)
	}

	// Nothing to mount: the hook is not called, and the response still says the agent
	// handles mounts.
	got, rosetta = nil, "unset"
	if res, err := s.Configure(context.Background(), &agentv1.ConfigureRequest{Hostname: "sb1"}); err != nil || !res.MountsApplied || rosetta != "unset" {
		t.Fatalf("configure without mounts: %+v %v (hook called: %v)", res, err, rosetta != "unset")
	}

	s.ApplyMounts = func([]*agentv1.ShareMount, string) error { return errors.New("no such device") }
	_, err = s.Configure(context.Background(), req)
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "no such device") {
		t.Fatalf("a failed mount must fail configure: %v", err)
	}
}

func TestCheckMounts(t *testing.T) {
	for _, c := range []struct {
		m  []*agentv1.ShareMount
		ok bool
	}{
		{[]*agentv1.ShareMount{{Tag: "tupac0", Target: "/data"}, {Tag: "tupac1", Target: "/data/sub"}}, true},
		{[]*agentv1.ShareMount{{Tag: "", Target: "/data"}}, false},
		{[]*agentv1.ShareMount{{Tag: "a b", Target: "/data"}}, false},
		{[]*agentv1.ShareMount{{Tag: "tupac0", Target: "data"}}, false},
		{[]*agentv1.ShareMount{{Tag: "tupac0", Target: "/"}}, false},
		{[]*agentv1.ShareMount{{Tag: "tupac0", Target: "/data"}, {Tag: "tupac1", Target: "/data/"}}, false},
	} {
		if err := checkMounts(c.m); (err == nil) != c.ok {
			t.Errorf("%v: ok=%v, got %v", c.m, c.ok, err)
		}
	}
}

func TestConfigureSyncsClock(t *testing.T) {
	s := NewServer(logging.Discard())
	s.SetHostname = func(string) error { return nil }
	var set []time.Time
	s.SetClock = func(t time.Time) error { set = append(set, t); return nil }
	ahead := time.Now().Add(time.Hour) // the guest slept for an hour
	if _, err := s.Configure(context.Background(), &agentv1.ConfigureRequest{HostTimeUnixNano: ahead.UnixNano()}); err != nil {
		t.Fatal(err)
	}
	if len(set) != 1 || !set[0].Equal(time.Unix(0, ahead.UnixNano())) {
		t.Fatalf("clock not set to the host's: %v", set)
	}
	if _, err := s.Configure(context.Background(), &agentv1.ConfigureRequest{HostTimeUnixNano: time.Now().UnixNano()}); err != nil || len(set) != 1 {
		t.Fatalf("a clock within a second must be left alone: %v %v", set, err)
	}
}
