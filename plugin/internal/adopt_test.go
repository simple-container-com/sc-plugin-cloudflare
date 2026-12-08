// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package cloudflare

import (
	"context"
	"fmt"
	"testing"

	. "github.com/onsi/gomega"
	cfImpl "github.com/pulumi/pulumi-cloudflare/sdk/v6/go/cloudflare"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/simple-container-com/api/pkg/api"
	"github.com/simple-container-com/api/pkg/api/logger"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Adopt-on-create for WorkersRoutes — see adopt.go for why this exists.
//
// These tests assert adoption *end to end* rather than by counting opaque
// ResourceOptions: `pulumi.WithMocks` fills `MockResourceArgs.ID` from the
// registration's import id (`sdk/go/pulumi/mocks.go`, v3.263.0:
// `ID: in.GetImportId()`). So a non-empty ID on the captured WorkersRoute
// registration *is* the engine seeing an import, and an empty one is a plain
// create. Nothing else sets that field for a mocked resource.

const workersRouteType = "cloudflare:index/workersRoute:WorkersRoute"

// routeImportIDs maps each captured WorkersRoute registration from its pattern
// to the import id the engine was handed ("" when none).
func (m *captureMocks) routeImportIDs() map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]string{}
	for _, a := range m.captured {
		if a.TypeToken != workersRouteType {
			continue
		}
		out[a.Inputs["pattern"].StringValue()] = a.ID
	}
	return out
}

// fakeLister returns a routeLister serving the given routes, and a counter of
// how many times it was called — the lookup is behind a sync.Once, so "once per
// deploy regardless of how many routes get registered" is part of the contract.
func fakeLister(routes ...cfImpl.GetWorkersRoutesResult) (routeLister, *int) {
	calls := 0
	return func(ctx *pulumi.Context, zoneID string) ([]cfImpl.GetWorkersRoutesResult, error) {
		calls++
		return routes, nil
	}, &calls
}

func liveRouteResult(pattern, id, script string) cfImpl.GetWorkersRoutesResult {
	return cfImpl.GetWorkersRoutesResult{Id: id, Pattern: pattern, Script: script}
}

// withFakeLister runs fn against a registrar whose route lookup is replaced,
// returning the captured registrations.
func withFakeLister(t *testing.T, lister routeLister, fn func(ctx *pulumi.Context, prov *provisioner) error) *captureMocks {
	t.Helper()
	m := &captureMocks{}
	err := pulumi.RunErr(func(ctx *pulumi.Context) error {
		r, err := Registrar(ctx, newRegistrarDescriptor("acct-x", "example.com", nil), pApi.ProvisionParams{Log: logger.New()})
		if err != nil {
			return err
		}
		prov := r.(*provisioner)
		// The seam: Registrar wires providerRouteLister, which would invoke the
		// real provider data source.
		prov.listRoutes = lister
		return fn(ctx, prov)
	}, pulumi.WithMocks("test-project", "test-stack", m))
	Expect(err).ToNot(HaveOccurred())
	return m
}

// A route left behind by an earlier destroy (they are retained on delete) must
// be adopted, not re-created. Without this the next deploy plans a create for a
// pattern that already exists and Cloudflare refuses it — a route pattern is
// unique per zone.
func TestAdopt_ExistingRouteIsImported(t *testing.T) {
	RegisterTestingT(t)

	// The real fixture this was built against: pattern
	// notifier.simple-forge.com/*, id 563d29dd3d564d7fb8b53d4dd39214ba, live in
	// Cloudflare and absent from Pulumi state.
	lister, calls := fakeLister(liveRouteResult("api.example.com/*", "563d29dd3d564d7fb8b53d4dd39214ba", "my-worker"))

	m := withFakeLister(t, lister, func(ctx *pulumi.Context, prov *provisioner) error {
		_, err := prov.NewWorkerScript(ctx, "my-worker", "api.example.com", "// script")
		return err
	})

	Expect(m.routeImportIDs()).To(Equal(map[string]string{
		"api.example.com/*": "zone-id-mock/563d29dd3d564d7fb8b53d4dd39214ba",
	}), "an existing route must be registered with sdk.Import(<zone>/<route>) so the engine adopts it instead of creating a duplicate pattern. The composite shape is the pulumi-cloudflare v6 ID format — a bare uuid here causes `invalid ID: expected urlencoded segments \"<zone_id>/<route_id>\"` on refresh. See adopt.go top-of-file comment.")
	Expect(*calls).To(Equal(1))
}

// The other call site. Both registrations go through routeOptions; a fix that
// covers only NewWorkerScript leaves every override-header rule wedged.
func TestAdopt_ExistingRouteIsImported_OverrideHeaderRule(t *testing.T) {
	RegisterTestingT(t)

	lister, _ := fakeLister(liveRouteResult("app.example.com/*", "route-id-override", "mystackmyservice-host-override-script"))

	m := withFakeLister(t, lister, func(ctx *pulumi.Context, prov *provisioner) error {
		_, err := prov.NewOverrideHeaderRule(ctx, api.Stack{Name: "mystack"}, pApi.OverrideHeaderRule{
			Name:     "myservice",
			FromHost: "app.example.com",
			ToHost:   pulumi.String("origin.example.net").ToStringOutput(),
		})
		return err
	})

	Expect(m.routeImportIDs()).To(Equal(map[string]string{
		"app.example.com/*": "zone-id-mock/route-id-override",
	}), "override-header rule's route must also carry the composite `<zone>/<route>` Import id — same pulumi-cloudflare v6 ID shape as the WorkerScript route.")
}

// A fresh stack in a zone holding unrelated routes must still plan a plain
// create. Adoption keys on the exact pattern, and matching anything looser
// would hand the stack someone else's route.
func TestAdopt_AbsentRouteIsCreated(t *testing.T) {
	RegisterTestingT(t)

	lister, calls := fakeLister(
		liveRouteResult("other.example.com/*", "unrelated-id", "someone-elses-worker"),
		// Deliberately close to, but not, the pattern we register.
		liveRouteResult("api.example.com/?", "near-miss-id", "near-miss-worker"),
	)

	m := withFakeLister(t, lister, func(ctx *pulumi.Context, prov *provisioner) error {
		_, err := prov.NewWorkerScript(ctx, "my-worker", "api.example.com", "// script")
		return err
	})

	Expect(m.routeImportIDs()).To(Equal(map[string]string{"api.example.com/*": ""}),
		"a pattern that does not already exist must be a plain create — no import id")
	Expect(*calls).To(Equal(1))
}

// A lookup failure must not fail the deploy. Without adoption we are exactly as
// good, and as bad, as before adopt.go existed; a token missing the `Workers
// Routes Read` scope must not be able to break a deploy that would otherwise
// succeed. It falls back to create, and warns.
func TestAdopt_ListerErrorFallsBackToCreate(t *testing.T) {
	RegisterTestingT(t)

	calls := 0
	lister := routeLister(func(ctx *pulumi.Context, zoneID string) ([]cfImpl.GetWorkersRoutesResult, error) {
		calls++
		return nil, fmt.Errorf("403 Authentication error (10000)")
	})

	m := withFakeLister(t, lister, func(ctx *pulumi.Context, prov *provisioner) error {
		_, err := prov.NewWorkerScript(ctx, "my-worker", "api.example.com", "// script")
		return err
	})

	Expect(m.routeImportIDs()).To(Equal(map[string]string{"api.example.com/*": ""}))
	// Still only one attempt — a failing lookup must not be retried per route.
	Expect(calls).To(Equal(1))
}

// A lookup that was canceled or timed out must fail the registration instead of
// falling back to "no adoption". The cancellation means the request is being
// torn down: the route will not reach the engine anyway, and continuing only
// hides that — the 2026-12-08 base-stack provision logged "context canceled"
// here, carried on, and its preview planned to delete the worker routes under a
// green run. See liveRoutes.
func TestAdopt_ListerCanceledFailsRegistration(t *testing.T) {
	for name, lookupErr := range map[string]error{
		"grpc Canceled":         status.Error(codes.Canceled, "context canceled"),
		"grpc DeadlineExceeded": status.Error(codes.DeadlineExceeded, "context deadline exceeded"),
		"wrapped grpc Canceled": fmt.Errorf("invoke cloudflare:index/getWorkersRoutes:getWorkersRoutes: %w", status.Error(codes.Canceled, "context canceled")),
		"context.Canceled":      fmt.Errorf("lookup: %w", context.Canceled),
		"flattened text":        fmt.Errorf("rpc error: code = Unknown desc = invocation of cloudflare:index/getWorkersRoutes:getWorkersRoutes returned an error: context canceled"),
	} {
		t.Run(name, func(t *testing.T) {
			RegisterTestingT(t)

			calls := 0
			lister := routeLister(func(ctx *pulumi.Context, zoneID string) ([]cfImpl.GetWorkersRoutesResult, error) {
				calls++
				return nil, lookupErr
			})

			for _, register := range map[string]func(ctx *pulumi.Context, prov *provisioner) error{
				"NewWorkerScript": func(ctx *pulumi.Context, prov *provisioner) error {
					_, err := prov.NewWorkerScript(ctx, "my-worker", "api.example.com", "// script")
					return err
				},
				"NewOverrideHeaderRule": func(ctx *pulumi.Context, prov *provisioner) error {
					_, err := prov.NewOverrideHeaderRule(ctx, api.Stack{Name: "mystack"}, pApi.OverrideHeaderRule{
						Name:     "myservice",
						FromHost: "app.example.com",
						ToHost:   pulumi.String("origin.example.net").ToStringOutput(),
					})
					return err
				},
			} {
				calls = 0
				m := &captureMocks{}
				var regErr error
				_ = pulumi.RunErr(func(ctx *pulumi.Context) error {
					r, err := Registrar(ctx, newRegistrarDescriptor("acct-x", "example.com", nil), pApi.ProvisionParams{Log: logger.New()})
					if err != nil {
						return err
					}
					prov := r.(*provisioner)
					prov.listRoutes = lister
					regErr = register(ctx, prov)
					return nil
				}, pulumi.WithMocks("test-project", "test-stack", m))

				Expect(regErr).To(HaveOccurred(), "a canceled route lookup must fail the registration, not fall back to create")
				Expect(regErr.Error()).To(ContainSubstring("canceled or timed out"))
				Expect(m.routeImportIDs()).To(BeEmpty(), "no WorkersRoute may be registered after an aborted lookup")
				Expect(calls).To(Equal(1))
			}
		})
	}
}

// A route whose live script differs from the one this stack wants is still
// adopted. The import step resolves and re-enters step generation with the
// imported state as `old` (`continueResourceImportEvent`), so the mismatch
// becomes an ordinary update repointing the route — refusing to adopt here
// would leave the stack wedged on the collision instead.
func TestAdopt_ScriptMismatchStillAdopts(t *testing.T) {
	RegisterTestingT(t)

	lister, _ := fakeLister(liveRouteResult("api.example.com/*", "stale-route-id", "a-previous-worker"))

	m := withFakeLister(t, lister, func(ctx *pulumi.Context, prov *provisioner) error {
		_, err := prov.NewWorkerScript(ctx, "my-worker", "api.example.com", "// script")
		return err
	})

	Expect(m.routeImportIDs()).To(Equal(map[string]string{"api.example.com/*": "zone-id-mock/stale-route-id"}))
}

// Both the WorkerScript's route and the OverrideHeaderRule's route must carry
// the `-v2` suffix in their Pulumi resource name. Changing this suffix
// invalidates every existing stack's state entry at the pre-v2 URN, which is
// the whole point — see adopt.go's top-of-file comment on the pulumi-cloudflare
// v6 ID-format migration. Removing the suffix without a corresponding bump
// elsewhere would re-expose the "invalid ID: expected urlencoded segments
// <zone_id>/<route_id>" preview failure that this plugin exists to prevent.
func TestAdopt_RouteNameHasV2Suffix(t *testing.T) {
	RegisterTestingT(t)

	lister, _ := fakeLister() // no live routes — plain create path
	m := withFakeLister(t, lister, func(ctx *pulumi.Context, prov *provisioner) error {
		if _, err := prov.NewWorkerScript(ctx, "my-worker", "api.example.com", "// script"); err != nil {
			return err
		}
		_, err := prov.NewOverrideHeaderRule(ctx, api.Stack{Name: "mystack"}, pApi.OverrideHeaderRule{
			Name:     "myservice",
			FromHost: "app.example.com",
			ToHost:   pulumi.String("origin.example.net").ToStringOutput(),
		})
		return err
	})

	Expect(m.namesByType(workersRouteType)).To(ConsistOf(
		"my-worker-worker-script-route-v2",
		"mystackmyservice-host-override-route-v2",
	), "both WorkersRoute call sites must emit `-v2` for the one-time URN migration")
}

// The zone is listed once per deploy, not once per route. Two registrations,
// one adopted and one created, share the single sync.Once lookup.
func TestAdopt_ZoneIsListedOncePerDeploy(t *testing.T) {
	RegisterTestingT(t)

	lister, calls := fakeLister(liveRouteResult("app.example.com/*", "route-id-override", "mystackmyservice-host-override-script"))

	m := withFakeLister(t, lister, func(ctx *pulumi.Context, prov *provisioner) error {
		if _, err := prov.NewWorkerScript(ctx, "my-worker", "api.example.com", "// script"); err != nil {
			return err
		}
		_, err := prov.NewOverrideHeaderRule(ctx, api.Stack{Name: "mystack"}, pApi.OverrideHeaderRule{
			Name:     "myservice",
			FromHost: "app.example.com",
			ToHost:   pulumi.String("origin.example.net").ToStringOutput(),
		})
		return err
	})

	Expect(m.routeImportIDs()).To(Equal(map[string]string{
		"api.example.com/*": "",
		"app.example.com/*": "zone-id-mock/route-id-override",
	}))
	Expect(*calls).To(Equal(1))
}

// A stack with no endpoints must not list the zone at all — the lookup is
// lazy, so adding it costs nothing on a registrar-only deploy (and cannot fail
// one).
func TestAdopt_NoRoutesNoLookup(t *testing.T) {
	RegisterTestingT(t)

	lister, calls := fakeLister()

	withFakeLister(t, lister, func(ctx *pulumi.Context, prov *provisioner) error {
		_, err := prov.ProvisionRecords(ctx, pApi.ProvisionParams{Log: logger.New()})
		return err
	})

	Expect(*calls).To(BeZero())
}
