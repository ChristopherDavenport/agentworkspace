package checkout

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
)

// asServiceError finds the one *ServiceError of kind in err, through errors.As and through
// ServiceErrors, and fails when it is not there.
func asServiceError(t *testing.T, err error, kind agentworkspace.ServiceErrorKind) *agentworkspace.ServiceError {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want kind %s", kind)
	}
	var se *agentworkspace.ServiceError
	if !errors.As(err, &se) {
		t.Fatalf("no ServiceError in %v", err)
	}
	for _, e := range agentworkspace.ServiceErrors(err) {
		if e.Kind == kind {
			return e
		}
	}
	t.Fatalf("no ServiceError of kind %s in %v (found kind %s)", kind, err, se.Kind)
	return nil
}

func TestMakeServiceErrorsHaveKinds(t *testing.T) {
	ctx := context.Background()
	f := newSvcFixture(t, nil)
	req := svcRequest(f.ws)
	req.Services[0].Image = "example/other:1"
	_, err := f.m.Make(ctx, req)
	if se := asServiceError(t, err, agentworkspace.ServiceImageNotListed); se.Service != "db" || se.Image != "example/other:1" {
		t.Errorf("not listed = %+v", se)
	}

	f = newSvcFixture(t, func(o *DockerOptions) { o.Services.Caps.Images = append(o.Services.Caps.Images, "example/gone:1") })
	req = svcRequest(f.ws)
	req.Services[1].Image = "example/gone:1"
	_, err = f.m.Make(ctx, req)
	if se := asServiceError(t, err, agentworkspace.ServiceImageMissing); se.Service != "cache" || se.Image != "example/gone:1" {
		t.Errorf("missing = %+v", se)
	}

	f = newSvcFixture(t, func(o *DockerOptions) { o.Services.MaxHeld = 1 })
	_, err = f.m.Make(ctx, svcRequest(f.ws))
	asServiceError(t, err, agentworkspace.ServiceTooMany)

	f = newSvcFixture(t, func(o *DockerOptions) { o.Services.Caps.MaxServices = 1 })
	_, err = f.m.Make(ctx, svcRequest(f.ws))
	asServiceError(t, err, agentworkspace.ServiceTooMany)

	f = newSvcFixture(t, func(o *DockerOptions) { o.Services.ReadyWithin = 300 * time.Millisecond })
	f.e.neverReady = "-svc-db"
	_, err = f.m.Make(ctx, svcRequest(f.ws))
	se := asServiceError(t, err, agentworkspace.ServiceNotReady)
	if se.Service != "db" || se.State != agentworkspace.ServiceStateStarting {
		t.Errorf("not ready = %+v", se)
	}
	for _, v := range []string{se.Service, se.Image, se.Output} {
		if strings.Contains(v, placePrefix) || strings.Contains(v, f.state) {
			t.Errorf("a field names a place or a path: %q", v)
		}
	}
	if !strings.Contains(err.Error(), "service db is starting") {
		t.Errorf("the text changed: %v", err)
	}
}

func TestValidateServicesJoinsOneServiceErrorForEachImage(t *testing.T) {
	err := agentworkspace.ValidateServices([]agentworkspace.Service{
		{Name: "a", Image: "x/a:1"}, {Name: "b", Image: "x/b:1"}, {Name: "c", Image: "ok:1"},
	}, agentworkspace.ServiceCaps{Images: []string{"ok:1"}})
	errs := agentworkspace.ServiceErrors(err)
	if len(errs) != 2 || errs[0].Service != "a" || errs[1].Service != "b" || errs[0].Kind != agentworkspace.ServiceImageNotListed {
		t.Errorf("ServiceErrors = %+v", errs)
	}
	if agentworkspace.ServiceErrors(errors.New("plain")) != nil || agentworkspace.ServiceErrors(nil) != nil {
		t.Error("a plain error has service errors")
	}
}

func TestDeriveReopenRunAndRestartServiceErrorsHaveKinds(t *testing.T) {
	ctx := context.Background()
	f, e := newSvcDeriveFixture(t, 4)
	first, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	// Derive past the cap.
	_, err = f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	asServiceError(t, err, agentworkspace.ServiceTooMany)
	// Reopen past the cap.
	if err := f.m.Rest(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	other, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.m.Reopen(ctx, first.ID)
	asServiceError(t, err, agentworkspace.ServiceTooMany)
	if _, err := f.m.Drop(ctx, other.ID); err != nil {
		t.Fatal(err)
	}
	// Run: an unknown name, and a name to a place with none.
	plan := svcPlan2
	plan.Services = []string{"web"}
	_, err = f.m.Run(ctx, f.srcID, plan)
	if se := asServiceError(t, err, agentworkspace.ServiceUnknown); se.Service != "web" {
		t.Errorf("unknown = %+v", se)
	}
	pf := newPlanFixture(t)
	plan.Services = []string{"db"}
	_, err = pf.m.Run(ctx, pf.srcID, plan)
	if se := asServiceError(t, err, agentworkspace.ServiceUnknown); se.Service != "db" {
		t.Errorf("none = %+v", se)
	}
	// RestartService: a service that does not become ready again.
	f.m.o.Services.ReadyWithin = 300 * time.Millisecond
	e.stuckOnRun = "-svc-db"
	_, err = f.m.RestartService(ctx, f.srcID, "db")
	se := asServiceError(t, err, agentworkspace.ServiceNotReady)
	if se.Service != "db" || se.State == "" {
		t.Errorf("restart = %+v", se)
	}
}
