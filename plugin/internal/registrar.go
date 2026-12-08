// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package cloudflare

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"

	"github.com/pkg/errors"
	cfImpl "github.com/pulumi/pulumi-cloudflare/sdk/v6/go/cloudflare"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/samber/lo"
	"github.com/simple-container-com/api/pkg/api"
	"github.com/simple-container-com/api/pkg/api/logger"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"

	cfApi "github.com/simple-container-com/sc-plugin-cloudflare/api"
)

type provisioner struct {
	provider  *cfImpl.Provider
	config    *cfApi.RegistrarConfig
	zone      *cfImpl.LookupZoneResult
	accountId string
	log       logger.Logger

	// Adopt-on-create for routes retained by an earlier destroy — see adopt.go.
	// The zone's routes are listed once per deploy, lazily, so a stack with no
	// endpoints never makes the call.
	listRoutes routeLister
	routesOnce sync.Once
	routes     map[string]liveRoute
	routesErr  error

	legacy legacyClaims

	// zonesByName caches cfImpl.LookupZone results by zone name. Empty
	// entry (and r.zone itself) carry the registrar's init-time zone.
	// Populated lazily by zoneFor() when a per-call BaseZone override
	// differs from the init-bound zone (Component ingress path). One
	// Cloudflare account can hold many zones — this lets a single
	// registrar instance serve them all without re-initializing the
	// Provider (duplicate-URN panic; live-caught 2026-11-17 on forge
	// provision 44157694221).
	zonesMu     sync.Mutex
	zonesByName map[string]*cfImpl.LookupZoneResult
}

func Registrar(ctx *sdk.Context, config api.RegistrarDescriptor, params pApi.ProvisionParams) (pApi.Registrar, error) {
	cfg, ok := config.Config.Config.(*cfApi.RegistrarConfig)
	if !ok {
		return nil, errors.Errorf("invalid config type %T is not *cloudflare.RegistrarConfig", config.Config.Config)
	}
	baseZoneName := cfg.ZoneName
	if params.DnsPreference != nil && params.DnsPreference.BaseZone != "" {
		baseZoneName = params.DnsPreference.BaseZone
		params.Log.Info(ctx.Context(), "stack overrides preferred base DNS zone from %q to %q", cfg.ZoneName, baseZoneName)
	}

	provider, err := cfImpl.NewProvider(ctx, cfg.AccountId, &cfImpl.ProviderArgs{
		ApiToken: sdk.StringPtr(cfg.AuthConfig.Credentials.Credentials),
	})
	if err != nil {
		return nil, errors.Wrapf(err, "failed to init pulumi")
	}
	if err := awaitRegistered(ctx, "cloudflare provider", cfg.AccountId, provider); err != nil {
		return nil, err
	}

	cfZone, err := cfImpl.LookupZone(ctx, &cfImpl.LookupZoneArgs{
		Filter: &cfImpl.GetZoneFilter{
			Name:  lo.ToPtr(baseZoneName),
			Match: "all",
			Account: &cfImpl.GetZoneFilterAccount{
				Id: lo.ToPtr(cfg.AccountId),
			},
		},
	}, sdk.Provider(provider))
	if err != nil {
		return nil, errors.Wrapf(err, "error retrieving zone ID for domain %q", baseZoneName)
	}

	return &provisioner{
		provider:    provider,
		config:      cfg,
		zone:        cfZone,
		accountId:   cfg.AccountId,
		log:         params.Log,
		listRoutes:  providerRouteLister(provider),
		zonesByName: map[string]*cfImpl.LookupZoneResult{baseZoneName: cfZone},
	}, nil
}

// zoneFor returns the Cloudflare zone this call should act on. Empty
// baseZone (legacy callers, client-stack `domain:` path, parent-stack
// records whose Component carries no BaseZone override) returns the
// init-bound zone directly. Non-empty baseZone matching the init-bound
// zone returns the same object (no lookup). A non-empty baseZone that
// names a DIFFERENT zone triggers a cfImpl.LookupZone inside the SAME
// provider — cached under its name so a parent stack that provisions
// multiple Components in the same zone shares one lookup.
//
// Used by ProvisionDomainForEndpoint. Other methods (NewRecord,
// NewOverrideHeaderRule, etc.) stay bound to r.zone because callers
// outside the Component-dispatch path don't carry a BaseZone today.
func (r *provisioner) zoneFor(ctx *sdk.Context, baseZone string) (*cfImpl.LookupZoneResult, error) {
	if baseZone == "" || baseZone == r.zone.Name {
		return r.zone, nil
	}
	r.zonesMu.Lock()
	defer r.zonesMu.Unlock()
	if cached, ok := r.zonesByName[baseZone]; ok {
		return cached, nil
	}
	zone, err := cfImpl.LookupZone(ctx, &cfImpl.LookupZoneArgs{
		Filter: &cfImpl.GetZoneFilter{
			Name:  lo.ToPtr(baseZone),
			Match: "all",
			Account: &cfImpl.GetZoneFilterAccount{
				Id: lo.ToPtr(r.accountId),
			},
		},
	}, sdk.Provider(r.provider))
	if err != nil {
		return nil, errors.Wrapf(err, "per-call zone lookup for %q", baseZone)
	}
	r.zonesByName[baseZone] = zone
	return zone, nil
}

func (r *provisioner) ProvisionRecords(ctx *sdk.Context, params pApi.ProvisionParams) (*api.ResourceOutput, error) {
	// Register every record first and await them as a batch afterwards — see
	// await.go on why the two phases must not be interleaved.
	res := make([]sdk.Output, 0, len(r.config.Records))
	pending := make([]registered, 0, len(r.config.Records))
	for _, record := range r.config.Records {
		var suffix string
		if lo.CountBy(r.config.Records, func(item api.DnsRecord) bool {
			return record.Name == item.Name
		}) > 1 {
			sum := md5.Sum([]byte(record.Value))
			suffix = hex.EncodeToString(sum[:])
		}
		recordName := fmt.Sprintf("%s%s-record", record.Name, suffix)

		var recordValue sdk.StringOutput
		recordValue = record.ValueOut
		if record.Value != "" {
			recordValue = sdk.String(record.Value).ToStringOutput()
		}
		args := &cfImpl.RecordArgs{
			ZoneId:  sdk.String(r.zone.ZoneId),
			Name:    sdk.String(record.Name),
			Type:    sdk.String(record.Type),
			Content: recordValue,
			Proxied: sdk.Bool(record.Proxied),
			Ttl:     sdk.Float64(1),
		}
		// Priority — only used by MX / SRV / URI records. pulumi-cloudflare's
		// Record resource treats an omitted Priority differently from
		// `Priority: 0`, so preserve the operator's `nil` as "not set".
		if record.Priority != nil {
			args.Priority = sdk.Float64Ptr(float64(*record.Priority))
		}
		created, err := cfImpl.NewRecord(ctx, recordName, args, sdk.Provider(r.provider))
		if err != nil {
			// This used to log and fall through to `res.ID()` on a nil *Record,
			// which panics — so the one path that noticed a failed record was
			// also the one path that could not report it.
			params.Log.Error(ctx.Context(), "failed to create record %q: %v", record.Name, err)
			return nil, errors.Wrapf(err, "failed to create record %q", record.Name)
		}
		pending = append(pending, registered{kind: "dns record", name: recordName, res: created})
		res = append(res, created.ID())
	}
	if err := awaitAll(ctx, pending...); err != nil {
		return nil, err
	}
	return &api.ResourceOutput{
		Ref: sdk.ToArrayOutput(res),
	}, nil
}

func (r *provisioner) MainDomain() string {
	return r.zone.Name
}

func (r *provisioner) NewRecord(ctx *sdk.Context, dnsRecord api.DnsRecord) (*api.ResourceOutput, error) {
	r.log.Info(ctx.Context(), "configure DNS record %q with type %q and value %q", dnsRecord.Name, dnsRecord.Type, dnsRecord.Value)
	var recordValue sdk.StringOutput
	recordValue = dnsRecord.ValueOut
	if dnsRecord.Value != "" {
		recordValue = sdk.String(dnsRecord.Value).ToStringOutput()
	}
	args := &cfImpl.RecordArgs{
		ZoneId:  sdk.String(r.zone.ZoneId),
		Name:    sdk.String(dnsRecord.Name),
		Type:    sdk.String(dnsRecord.Type),
		Content: recordValue,
		Proxied: sdk.Bool(dnsRecord.Proxied),
		Ttl:     sdk.Float64(1),
	}
	// Priority — see the bulk ProvisionRecords comment above for the
	// same contract.
	if dnsRecord.Priority != nil {
		args.Priority = sdk.Float64Ptr(float64(*dnsRecord.Priority))
	}
	// URN name MUST be unique across a Pulumi state. ProvisionRecords
	// above has a shared-name dedup (md5-suffix) that we cannot reach
	// from the per-record NewRecord path the sidecar calls — each RPC
	// walks this function in isolation, with no cross-record context.
	// So compute a stable per-record suffix unconditionally: type + the
	// first 4 bytes of md5(value). Different type on the same name (MX
	// 10/20 at `@`, or a CNAME + TXT at `_acme-challenge`) → distinct
	// URNs. Same type on the same name with different values (MX ×2 at
	// `@`) → distinct URNs via the value hash. A single apex record
	// keeps a stable URN across redeploys because inputs are stable.
	//
	// Live-caught 2026-11-03 on navizon-infra preview run 41728410380:
	// four apex records (`@` TXT verification, two MX, SPF) collided
	// at `urn:...::cloudflare:index/record:Record::@-record`. Proton
	// Mail MX pair is the primary consumer of this fix.
	urnName, opts := recordURNName(dnsRecord)
	if len(opts) > 0 && !strings.EqualFold(dnsRecord.Type, "CNAME") && !r.legacy.claim(dnsRecord.Name) {
		opts = nil
	}
	ref, err := cfImpl.NewRecord(ctx, urnName, args, append(opts, sdk.Provider(r.provider))...)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to create record %q", dnsRecord.Name)
	}
	if err := awaitRegistered(ctx, "dns record", dnsRecord.Name, ref); err != nil {
		return nil, err
	}

	return &api.ResourceOutput{
		Ref: ref.ID(),
	}, nil
}

// ProvisionDomainForEndpoint points the domain straight at the endpoint with a proxied
// record — which is what gives it a certificate — and deploys a worker to rewrite the
// Host header so the endpoint recognises the request. No edge resource of our own is
// involved, so the record can be created before the rule.
//
// Per-call zone override: when endpoint.BaseZone names a zone other than the
// registrar's init-bound zone (Component ingress path from the parent stack, where
// DnsPreference wasn't threaded at init), zoneFor() looks it up on the same
// provider. All downstream method calls happen on a shallow-copy *provisioner
// whose `zone` field is the per-call zone — so NewRecord's `r.zone.ZoneId`,
// NewOverrideHeaderRule's WorkersRoute `ZoneId`, etc. all land on the correct
// zone without re-initializing the Cloudflare Provider (which would otherwise
// trip a Duplicate URN panic at `pulumi:providers:cloudflare::<accountId>`).
//
// Live-caught 2026-11-17 on forge provision 44157694221. See
// forge/docs/design/2026-11-17/component-parent-dns-wiring/ for the full
// architecture rationale + the rejected alternatives.
func (r *provisioner) ProvisionDomainForEndpoint(ctx *sdk.Context, stack api.Stack, endpoint pApi.DomainEndpoint) (*api.ResourceOutput, error) {
	effective := r
	if endpoint.BaseZone != "" && endpoint.BaseZone != r.zone.Name {
		zone, err := r.zoneFor(ctx, endpoint.BaseZone)
		if err != nil {
			return nil, errors.Wrapf(err, "resolving BaseZone %q for endpoint %q", endpoint.BaseZone, endpoint.Domain)
		}
		// Shallow-copy with the per-call zone + a fresh routes cache
		// (routes are zone-scoped; the init-zone's cache does not apply
		// to the override zone). Provider + accountId stay shared —
		// that's the whole point of per-call routing.
		shadow := *r
		shadow.zone = zone
		shadow.routes = nil
		shadow.routesErr = nil
		shadow.routesOnce = sync.Once{}
		shadow.listRoutes = providerRouteLister(r.provider)
		effective = &shadow
	}

	effective.log.Info(ctx.Context(), "configure CNAME DNS record %q for stack %q on zone %q...", endpoint.Domain, stack.Name, effective.zone.Name)

	record, err := effective.NewRecord(ctx, api.DnsRecord{
		Name:     endpoint.Domain,
		Type:     "CNAME",
		ValueOut: endpoint.TargetHost.ToStringOutput(),
		Proxied:  true,
	})
	if err != nil {
		effective.log.Error(ctx.Context(), "failed to create DNS record %q: %s", endpoint.Domain, err.Error())
		return nil, errors.Wrapf(err, "failed to create DNS record %q", endpoint.Domain)
	}
	if _, err := effective.NewOverrideHeaderRule(ctx, stack, pApi.OverrideHeaderRule{
		Name:     endpoint.Name,
		FromHost: endpoint.Domain,
		ToHost:   endpoint.TargetHost,
	}); err != nil {
		effective.log.Error(ctx.Context(), "failed to create override header rule for %q", endpoint.Domain)
		return nil, errors.Wrapf(err, "failed to create override host rule from %q", endpoint.Domain)
	}
	return record, nil
}

func (r *provisioner) NewWorkerScript(ctx *sdk.Context, workerName string, hostName string, script string) (*api.ResourceOutput, error) {
	ruleName := fmt.Sprintf("%s-worker-script", workerName)
	r.log.Info(ctx.Context(), "configure cloudflare worker script %q...", workerName)
	workerScript, err := cfImpl.NewWorkerScript(ctx, fmt.Sprintf("%s-worker-script", workerName), &cfImpl.WorkerScriptArgs{
		ScriptName: sdk.String(workerName),
		AccountId:  sdk.String(r.accountId),
		Content:    sdk.String(script),
	}, sdk.Provider(r.provider))
	if err != nil {
		return nil, err
	}
	// Pulumi RESOURCE NAME intentionally carries the `-v2` suffix: a stack with
	// state at the pre-v2 URN (`<ruleName>-route`) plans a *delete* of the old
	// entry and a *create* of the new one. The delete is a no-op against
	// Cloudflare because `sdk.RetainOnDelete(true)` tells the engine to drop
	// the state entry WITHOUT calling the provider's Delete — so the broken
	// bare-uuid ID (pulumi-cloudflare v6 schema change) never reaches the
	// provider; the live route is undisturbed; the create re-adopts it by
	// pattern through `routeOptions`. See adopt.go for the full rationale.
	// Future provider ID-shape changes bump the suffix once per migration.
	routeName := fmt.Sprintf("%s-route-v2", ruleName)
	routePattern := fmt.Sprintf("%s/*", hostName)
	routeOpts, err := r.routeOptions(ctx, routePattern, workerName, sdk.Provider(r.provider), sdk.RetainOnDelete(true))
	if err != nil {
		return nil, errors.Wrapf(err, "worker route %q", routePattern)
	}
	workerRoute, err := cfImpl.NewWorkersRoute(ctx, routeName, &cfImpl.WorkersRouteArgs{
		ZoneId:  sdk.String(r.zone.ZoneId),
		Pattern: sdk.String(routePattern),
		Script:  workerScript.ScriptName,
	}, routeOpts...)
	if err != nil {
		return nil, err
	}
	ctx.Export(fmt.Sprintf("%s-route", ruleName), workerRoute.ToWorkersRouteOutput())

	ctx.Export(fmt.Sprintf("%s-script", ruleName), workerScript.ToWorkerScriptOutput())

	if err := awaitAll(
		ctx,
		registered{kind: "worker script", name: workerName, res: workerScript},
		registered{kind: "worker route", name: routePattern, res: workerRoute},
	); err != nil {
		return nil, err
	}
	return &api.ResourceOutput{
		Ref: workerRoute.ID(),
	}, nil
}

func (r *provisioner) NewOverrideHeaderRule(ctx *sdk.Context, stack api.Stack, rule pApi.OverrideHeaderRule) (*api.ResourceOutput, error) {
	ruleName := fmt.Sprintf("%s%s-host-override", stack.Name, rule.Name)
	// rule.ToHost is an sdk.StringInput — usually an unresolved Output, since the
	// endpoint it names is typically created in the same deploy. Formatting it here
	// printed literal junk (`to {%!q(*internal.OutputState=&{0xc000...})}`) and was
	// a genuine data race: fmt reflects over the OutputState's value field while the
	// SDK's registration goroutine is resolving it (`go test -race` on
	// TestURNContract_OverrideHeaderRuleName reports it against this line). Log the
	// host that is actually a string; the target is visible in the route's own
	// progress output.
	r.log.Info(ctx.Context(), "configure cloudflare worker script overriding header for host %q...", rule.FromHost)
	scriptName := fmt.Sprintf("%s-script", ruleName)

	headerCode := ""
	footerCode := ""
	pagesCode := ""
	if rule.PathPrefix != "" {
		pagesCode += fmt.Sprintf(`url.pathname = '%s' + url.pathname;`, rule.PathPrefix)
	}
	if rule.OverridePages != nil {
		if rule.OverridePages.IndexPage != "" {
			pagesCode += fmt.Sprintf(`
	if (url.pathname == '/') { url.pathname += '/%s'; } else if (url.pathname.endsWith('/')) { url.pathname = url.pathname + '%s'; }
`, rule.OverridePages.IndexPage, rule.OverridePages.IndexPage)
		}
		if rule.OverridePages.NotFoundPage != "" {
			pagesCode += fmt.Sprintf(`
	let res = await fetch(url.toString(), request);
	if (res.status == 404) {
		url.pathname = '/%s';
	} else {
		return res;
	}
`, rule.OverridePages.NotFoundPage)
		}
	}

	if rule.BasicAuth != nil {
		headerCode += fmt.Sprintf(`
	const USERNAME = '%s'
	const PASSWORD = '%s'
	const REALM = '%s'
`, rule.BasicAuth.Username, rule.BasicAuth.Password, rule.BasicAuth.Realm)
		pagesCode = `
	  const authorization = request.headers.get('authorization')
	  if (!request.headers.has('authorization')) {
		return getUnauthorizedResponse(
		  'Provide User Name and Password to access this page.',
		)
	  }
	  const credentials = parseCredentials(authorization)
	  if (credentials[0] !== USERNAME || credentials[1] !== PASSWORD) {
		return getUnauthorizedResponse(
		  'The User Name and Password combination you have entered is invalid.',
		)
	  }
` + pagesCode
		footerCode += `
	function parseCredentials(authorization) {
	  const parts = authorization.split(' ')
	  const plainAuth = atob(parts[1])
	  const credentials = plainAuth.split(':')
	  return credentials
	}

	function getUnauthorizedResponse(message) {
	  let response = new Response(message, {
		status: 401,
	  })
	  response.headers.set('WWW-Authenticate', 'Basic realm=' + REALM)
	  return response
	}
`
	}
	workerScriptCode := `
%s 

addEventListener('fetch', event => {
  // Defence in depth: an unhandled throw anywhere in handleRequest is rendered
  // by Cloudflare as error 1101 "Worker threw exception" — an opaque branded
  // error page, with the thrown message visible only in Workers analytics and
  // the origin never contacted. Catch it, log it (so wrangler tail and the
  // dashboard name the real fault) and answer 502 with the message instead, so
  // an edge-side defect reads as a gateway failure rather than a site outage.
  event.respondWith(
    handleRequest(event.request).catch(err => {
      console.error("host-override worker failed:", (err && err.stack) || String(err));
      return new Response("host override worker error: " + ((err && err.message) || String(err)), {
        status: 502,
        headers: { "content-type": "text/plain; charset=utf-8" },
      });
    })
  );
});

async function handleRequest(origRequest) {
	const overrideHost = "%s";
	const url = new URL(origRequest.url);
    const origHost = new URL(origRequest.url).hostname; 
	url.hostname = overrideHost;

	// Workers overwrite Host on the outbound fetch with the override hostname, so an
	// upstream that serves more than one domain cannot tell which one the visitor asked
	// for. Forward the original under X-Forwarded-Host. set(), never append: a
	// client-supplied X-Forwarded-Host is replaced, so the upstream can trust this value
	// exactly as far as it trusts the worker.
	const fwdHeaders = new Headers(origRequest.headers);
	fwdHeaders.set("X-Forwarded-Host", origHost);

	// A GET/HEAD Request MUST NOT carry a body: the Fetch spec makes that
	// combination a TypeError, and because the throw was unhandled it surfaced
	// to visitors as Cloudflare error 1101 "Worker threw exception" (the fetch
	// listener now catches it too, but this is the actual fault).
	// origRequest.body is non-null for a GET the moment a client sends one —
	// rare from a browser, routine from proxies, crawlers, API clients and
	// curl -X GET --data. Confirmed 2026-11-26: 54 1101s in 25 minutes on
	// talk.simple-forge.com, every one with subrequests=0 in
	// workersInvocationsAdaptive, i.e. the script died HERE, before its fetch()
	// to the origin. Dropping the body is what every conforming intermediary
	// does with it.
	const methodAllowsBody = origRequest.method !== "GET" && origRequest.method !== "HEAD";
	const request = new Request(url, {
		headers: fwdHeaders,
		method: origRequest.method,
		body: methodAllowsBody ? origRequest.body : null,
	});

	%s

	let origResponse = await fetch(request, {
		redirect: "manual"
	});

	// Pass through redirect responses to the browser without following them
	if (origResponse.status >= 300 && origResponse.status < 400) {
		const location = origResponse.headers.get("Location");
		if (location) {
			const target = new URL(location, url);

			// Only rewrite hostname AND merge query params if redirect is to our
			// target upstream. External redirects (S3 presigned URLs, OAuth, etc.)
			// must pass through unchanged — extra query params break S3 signatures
			// and may leak request secrets (e.g. ?secret=) to third parties.
			if (target.hostname === overrideHost) {
				// merge original query string with redirect's own query params
				// redirect params take precedence over original request params
				if (url.search) {
					const origParams = new URLSearchParams(url.search);
					const targetParams = new URLSearchParams(target.search);
					for (const [key, value] of origParams) {
						if (!targetParams.has(key)) {
							targetParams.append(key, value);
						}
					}
					target.search = targetParams.toString();
				}
				target.hostname = origHost;
				target.protocol = new URL(request.url).protocol;
			}

			// Preserve all headers from the original response (including Set-Cookie)
			// and update only the Location header
			const headers = new Headers(origResponse.headers);
			headers.set("Location", target.toString());

			return new Response(null, {
				status: origResponse.status,
				statusText: origResponse.statusText,
				headers: headers,
			});
		}
	}

	let response = new Response(origResponse.body, {
		status: origResponse.status,
		statusText: origResponse.statusText,
		headers: origResponse.headers
	});

	// Headers.get() returns null — never the empty string — for a header that
	// is absent, so the original empty-string comparisons were always true and
	// these branches ran unconditionally. That set a literal
	// "content-length: null" and "www-authenticate: null" on every response
	// (observed live on talk.simple-forge.com and app.simple-forge.com,
	// 2026-11-26). Test for the value being present instead.

	// to pass original content-length if x-content-length is specified
	const xContentLength = response.headers.get("x-content-length");
	if (response.headers.get("content-length") == "0" && xContentLength) {
		response.headers.set("content-length", xContentLength)
	}
	// to pass original www-authenticate remapped by AWS
	const remappedAuth = response.headers.get("x-amzn-remapped-www-authenticate");
	if (remappedAuth) {
		response.headers.append("www-authenticate", remappedAuth);
	}
	return response
};

%s
`
	workerScript, err := cfImpl.NewWorkerScript(ctx, scriptName, &cfImpl.WorkerScriptArgs{
		ScriptName: sdk.String(scriptName),
		AccountId:  sdk.String(r.accountId),
		Content:    sdk.Sprintf(workerScriptCode, sdk.String(headerCode), rule.ToHost, sdk.String(pagesCode), sdk.String(footerCode)),
	}, sdk.Provider(r.provider))
	if err != nil {
		r.log.Error(ctx.Context(), "failed to create worker script: "+err.Error())
		return nil, errors.Wrapf(err, "failed to create worker script")
	}
	ctx.Export(fmt.Sprintf("%s-script", ruleName), workerScript.ToWorkerScriptOutput())

	// -v2 suffix: see the matching comment in NewWorkerScript above and the
	// top of adopt.go. Same one-time URN migration mechanism for every
	// override-header rule's route.
	routeName := fmt.Sprintf("%s-route-v2", ruleName)
	routePattern := fmt.Sprintf("%s/*", rule.FromHost)
	routeOpts, err := r.routeOptions(ctx, routePattern, scriptName, sdk.Provider(r.provider), sdk.RetainOnDelete(true))
	if err != nil {
		r.log.Error(ctx.Context(), "failed to resolve worker route options: "+err.Error())
		return nil, errors.Wrapf(err, "worker route %q", routePattern)
	}
	workerRoute, err := cfImpl.NewWorkersRoute(ctx, routeName, &cfImpl.WorkersRouteArgs{
		ZoneId:  sdk.String(r.zone.ZoneId),
		Pattern: sdk.String(routePattern),
		Script:  workerScript.ScriptName,
	}, routeOpts...)
	if err != nil {
		return nil, err
	}
	ctx.Export(fmt.Sprintf("%s-route", ruleName), workerRoute.ToWorkersRouteOutput())

	if err := awaitAll(
		ctx,
		registered{kind: "worker script", name: scriptName, res: workerScript},
		registered{kind: "worker route", name: routePattern, res: workerRoute},
	); err != nil {
		return nil, err
	}

	return &api.ResourceOutput{
		Ref: workerRoute.ID(),
	}, nil
}

// recordURNName names the Pulumi resource for one DNS record.
//
// 2026-11-04 — #13 renamed every record from "<name>-record" to
// "<name>-<type>-<md5(type|value)[:4]>-record" without an alias. Existing
// stacks then planned a create for a record Cloudflare already held and
// failed with 81053 ("An A, AAAA, or CNAME record with that host already
// exists"); app-ai-innmind staging broke on its ACM validation CNAME. A
// CNAME is the only record at its host, so it needs no value hash: it keeps
// one name per host, a changed target (a reissued certificate's validation
// value) is an in-place update instead of a second record, and the alias
// carries stacks deployed before #13 over without a replace. Other types may
// repeat at one name (MX, TXT, A round-robin), so they keep the value hash
// from #13; before #13 they could not coexist at one name in this path.
func recordURNName(dnsRecord api.DnsRecord) (string, []sdk.ResourceOption) {
	if strings.EqualFold(dnsRecord.Type, "CNAME") {
		legacy := fmt.Sprintf("%s-record", dnsRecord.Name)
		return fmt.Sprintf("%s-CNAME-record", dnsRecord.Name), []sdk.ResourceOption{sdk.Aliases([]sdk.Alias{{Name: sdk.String(legacy)}})}
	}
	sum := md5.Sum([]byte(dnsRecord.Type + "|" + dnsRecord.Value))
	urn := fmt.Sprintf("%s-%s-%s-record", dnsRecord.Name, dnsRecord.Type, hex.EncodeToString(sum[:4]))
	// An A or AAAA record at a host that a stack deployed before #13 owns is
	// that stack's one record there: before #13 two records could not share a
	// name in this path. #13 renamed it too, with no alias, so a stack's first
	// deploy after it plans to delete the live record and create an identical
	// one under the new name, and the create fails ("an identical record
	// already exists") or, in a different order, drops the record. Carry it
	// over like the CNAME. MX and TXT repeat at a name, so they stay unaliased:
	// two resources aliasing one old URN is an engine error.
	if strings.EqualFold(dnsRecord.Type, "A") || strings.EqualFold(dnsRecord.Type, "AAAA") {
		legacy := fmt.Sprintf("%s-record", dnsRecord.Name)
		return urn, []sdk.ResourceOption{sdk.Aliases([]sdk.Alias{{Name: sdk.String(legacy)}})}
	}
	return urn, nil
}
