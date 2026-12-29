package router

import (
	"context"
	"errors"
	ratelimit "github.com/Bengo-Hub/shared-ratelimit"
	tenantmod "github.com/bengobox/logistics-service/internal/modules/tenant"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"go.uber.org/zap"

	"github.com/Bengo-Hub/httpware"
	"github.com/Bengo-Hub/httpware/objectstore"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/redis/go-redis/v9"

	"github.com/bengobox/logistics-service/internal/config"
	"github.com/bengobox/logistics-service/internal/consts"
	"github.com/bengobox/logistics-service/internal/http/handlers"
	appmw "github.com/bengobox/logistics-service/internal/middleware"
	"github.com/bengobox/logistics-service/internal/modules/identity"
	"github.com/bengobox/logistics-service/internal/modules/rbac"
)

func New(log *zap.Logger, health *handlers.HealthHandler, authMiddleware *authclient.AuthMiddleware, idSvc *identity.Service, lh *handlers.LogisticsHandler, rh *handlers.RoutingHandler, th *handlers.TrackingHandler, zh *handlers.ZonesHandler, rbacH *handlers.RBACHandler, rdb *redis.Client, cfg *config.Config, allowedOrigins []string, serviceConfigH *handlers.ServiceConfigHandler, earningsH *handlers.EarningsHandler, sseH *handlers.SSEHandler, rbacSvc *rbac.Service, telH *handlers.TelemetryHandler, shipmentH *handlers.ShipmentHandler, shiftH *handlers.ShiftHandler, analyticsH *handlers.AnalyticsHandler, validator *authclient.Validator, fleetWSH *handlers.FleetTrackingWSHandler, notifH *handlers.NotificationsHandler, tenantExport http.Handler, crmLinks http.Handler) http.Handler {
	// Plan limits for routing and live tracking are monthly (*_per_month in the subscriptions
	// catalog), so they count on the calendar-month window.
	quota := ratelimit.NewMonthlyQuota(rdb)
	limiter := ratelimit.NewLimiter(rdb, log, "logistics")
	var tickets *appmw.StreamTickets
	if rdb != nil {
		ttl := appmw.DefaultStreamTicketTTL
		if cfg != nil {
			ttl = cfg.Auth.StreamTicketTTL
		}
		tickets = appmw.NewStreamTickets(appmw.NewRedisTicketStore(rdb), ttl)
	}
	r := chi.NewRouter()

	r.Use(chimw.RequestID)
	// Never chi RealIP: it trusts client-sent True-Client-IP/X-Forwarded-For.
	r.Use(ratelimit.TrustedRealIP)
	r.Use(httpware.RequestID)
	r.Use(httpware.Logging(log))
	r.Use(httpware.Recover(log))
	// Timeout cancels the request context at 30s, which killed every WebSocket and SSE stream.
	r.Use(httpware.BypassForStreaming(chimw.Timeout(30 * time.Second)))
	r.Use(httpware.CORS(httpware.StandardCORS(allowedOrigins)))
	// Per-IP abuse limit (logistics had none). After CORS so 429s carry CORS headers;
	// WebSocket, SSE and health probes are exempt (ratelimit.SkipStreaming).
	r.Use(limiter.Middleware(ratelimit.IPKey, 300, time.Minute))

	r.Get("/healthz", health.Liveness)
	r.Get("/readyz", health.Readiness)
	r.Get("/metrics", health.Metrics)
	r.Get("/v1/docs/*", handlers.SwaggerUI)

	// Rider KYC documents and proof-of-delivery files on the shared object storage
	// (httpware/objectstore), private: responses carry presigned links. Local development keeps
	// files under MEDIA_ROOT, served at /media with links signed by the internal service key.
	handlers.RegisterMediaTypes()
	if cfg != nil {
		store, err := objectstore.New("logistics", objectstore.FromEnv(),
			objectstore.WithLocalSigner(httpware.NewMediaSigner(cfg.Subscriptions.APIKey, 12*time.Hour)))
		if err != nil {
			log.Error("object storage misconfigured, uploads unavailable", zap.Error(err))
		} else {
			handlers.SetMediaStore(store)
			if files := store.MediaHandler(); files != nil {
				r.Handle("/media/*", http.StripPrefix("/media", files))
			}
		}
	}

	// Upload requires a signed-in tenant user (it accepted anonymous uploads before).
	mediaHandler := handlers.NewMediaHandler(log)
	if authMiddleware != nil {
		r.With(authMiddleware.RequireAuth).Post("/api/v1/media/upload", mediaHandler.Upload)
	}

	// Public tracking endpoint (no auth required)
	if th != nil {
		r.Get("/api/v1/track/{trackingCode}", th.TrackByCode)
	}

	// Platform admin config routes (platform owner only, outside tenant scope)
	r.Route("/api/v1/admin", func(admin chi.Router) {
		if authMiddleware != nil {
			admin.Use(authMiddleware.RequireAuth)
		}
		admin.Use(authclient.RequirePlatformOwner())
		if serviceConfigH != nil {
			serviceConfigH.RegisterPlatformRoutes(admin)
		}
		// The platform default delivery policy (validated; drops tenants' cached quotes).
		if zh != nil {
			admin.Get("/delivery-policy", zh.GetPlatformPolicy)
			admin.Put("/delivery-policy", zh.SavePlatformPolicy)
		}
	})

	// NOTE: S2S dispatch routes (/api/v1/s2s/dispatch/...) are registered INSIDE the /api/v1 group
	// below, as a STATIC sub-route. A separate top-level r.Route("/api/v1/s2s/dispatch") is shadowed
	// by the /api/v1 mount — chi routes /api/v1/s2s/... into the /api/v1/{tenant} subrouter (matching
	// "s2s" as a tenant slug) and never reaches it, returning 404. Keeping them in-group fixes that.

	r.Route("/api/v1", func(api chi.Router) {
		// Apply auth + subscription enforcement with granular control:
		// Public GET endpoints (zones, routing, ETA) skip auth for guest checkout support.
		// Other GET requests: auth required, subscription check skipped (read-only).
		// Mutation requests: both auth and subscription enforcement required.
		if authMiddleware != nil {
			api.Use(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					path := r.URL.Path
					// S2S dispatch endpoints authenticate via INTERNAL_SERVICE_KEY (requireServiceKey),
					// not a user JWT — skip the JWT/RBAC/subscription middleware for them.
					if strings.HasPrefix(path, "/api/v1/s2s/") {
						next.ServeHTTP(w, r)
						return
					}
					// The OpenAPI spec is public so the /v1/docs page can load it.
					if path == "/api/v1/openapi.json" {
						next.ServeHTTP(w, r)
						return
					}
					// WebSocket and SSE handshakes: a browser cannot set an Authorization header
					// on them, so these routes take a single-use "?ticket=" from POST
					// /{tenant}/stream-ticket (or a Bearer header) instead of the standard
					// RequireAuth below. An access token in the URL is never accepted. Sets
					// claims in context on success so TenantV2/RequireFeature/RequireRateLimit
					// downstream behave exactly as they do for a normal authenticated request.
					if r.Method == http.MethodGet && appmw.IsStreamPath(path) {
						authedR, ok := appmw.AuthenticateWS(validator, tickets, w, r)
						if !ok {
							return
						}
						next.ServeHTTP(w, authedR)
						return
					}
					// Public read-only endpoints — skip auth entirely for guest checkout
					if r.Method == http.MethodGet && isPublicGuestRead(path) {
						next.ServeHTTP(w, r)
						return
					}
					// All other requests require authentication
					authMiddleware.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						// GET/HEAD/OPTIONS always pass through (read-only). A stream ticket only
						// opens the read-only live streams, so it is treated as a read too.
						if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions || isStreamTicketPath(path) {
							next.ServeHTTP(w, r)
							return
						}
						// Mutations: enforce an active subscription. Gating-exempt tokens
						// (platform owner, subscription-exempt, demo, service-charge) pass via
						// IsSubscriptionActive(). SEC-3 (auth-client v0.10.0): a tenant superuser
						// is NOT exempt and must hold an active subscription like any tenant user.
						claims, ok := authclient.ClaimsFromContext(r.Context())
						if !ok || claims.IsSubscriptionActive() {
							next.ServeHTTP(w, r)
							return
						}
						// Uniform 7-day grace: an EXPIRED tenant still within the grace
						// window passes (surfacing X-Sub-Grace-Days-Left) instead of a 403.
						if left, inGrace := claims.GraceDaysLeft(7); inGrace {
							w.Header().Set("X-Sub-Grace-Days-Left", strconv.Itoa(left))
							next.ServeHTTP(w, r)
							return
						}
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusForbidden)
						_, _ = w.Write([]byte(`{"error":"Your subscription is not active. Please renew to continue.","code":"subscription_inactive","upgrade":true}`))
					})).ServeHTTP(w, r)
				})
			})
			// Module gate: block the WHOLE logistics module (reads and writes alike) for a
			// tenant whose plan never included it. Safe at this top level: the S2S (/api/v1/s2s/)
			// and public zones/routing/track reads above skip RequireAuth entirely (no claims to
			// gate on), and logistics-ui has no service-level /auth/me — it uses SSO's own
			// /api/v1/auth/me directly for bootstrap.
			api.Use(authclient.RequireServiceAccess("logistics"))
			// Mutations-only annual support-fee gate for a perpetual/one-time-license tenant
			// (e.g. boi-enterprises on POWERSUITE_DUKA_GOLD_ONE_TIME, which already includes
			// logistics from Tier 1) whose support fee has gone unpaid past its 7-day grace
			// window — independent axis from the subscription gate above. No-ops for every
			// tenant without a support-fee obligation at all.
			// The stream ticket is a read (it only opens the live streams), so it skips this gate.
			supportFee := authclient.RequireSupportFeeCurrentForMutations(7)
			api.Use(func(next http.Handler) http.Handler {
				gated := supportFee(next)
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if isStreamTicketPath(r.URL.Path) {
						next.ServeHTTP(w, r)
						return
					}
					gated.ServeHTTP(w, r)
				})
			})
		}

		if idSvc != nil {
			api.Use(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					ctx := r.Context()
					claims, ok := authclient.ClaimsFromContext(ctx)
					// Only members whose token lets logistics keep them (user_services claim).
					if ok && claims.Subject != "" && claims.AllowsUserService("logistics") {
						subject, _ := uuid.Parse(claims.Subject)
						slug := claims.GetTenantSlug()
						if slug != "" {
							jitUser, err := idSvc.EnsureUserFromToken(ctx, subject, slug, map[string]any{
								"email":             claims.Email,
								"roles":             claims.Roles,
								"is_platform_owner": claims.IsPlatformOwner,
							})
							if errors.Is(err, tenantmod.ErrNotEntitled) && !claims.IsPlatformOwner {
								w.Header().Set("Content-Type", "application/json")
								w.WriteHeader(http.StatusForbidden)
								_, _ = w.Write([]byte(`{"code":"logistics_not_in_plan","error":"Logistics is not part of your subscription."}`))
								return
							}
							if err != nil {
								log.Warn("jit provisioning failed", zap.Error(err))
							}
							// Ensure tenant UUID is in context for downstream handlers.
							// TenantV2 middleware may only have the slug; resolve it now.
							if httpware.GetTenantID(ctx) == "" && jitUser != nil {
								tid := jitUser.TenantID
								if tid != uuid.Nil {
									ctx = httpware.WithTenantID(ctx, tid.String())
									r = r.WithContext(ctx)
								}
							}
						}
					}
					next.ServeHTTP(w, r)
				})
			})
		}

		// Serve OpenAPI spec (public, no auth required)
		api.Get("/openapi.json", handlers.OpenAPIJSON)

		// Service-to-service dispatch (create + assign delivery tasks for external services like
		// pos-api). Registered as FLAT routes (explicit static /s2s/dispatch/... path, inline
		// requireServiceKey) rather than a nested Route/Mount — a nested Mount's "/*" catch-all
		// collides with the sibling "/{tenant}" Mount so the group middleware runs but the leaf never
		// matches (→ 404). The /api/v1 JWT/RBAC/subscription middleware is skipped for /s2s/ paths.
		// Tenant export for auth-api's SSO tenant backups (httpware/tenantexport), same flat static
		// route and service key as the dispatch routes below.
		if tenantExport != nil && cfg != nil && cfg.Treasury.InternalServiceKey != "" {
			api.With(requireServiceKey(cfg.Treasury.InternalServiceKey)).Get("/s2s/tenant-export", tenantExport.ServeHTTP)
		}
		// marketflow's "does logistics still link this CRM contact" check before it deletes an
		// erased person's contact (delivery tasks keep crm_contact_id in their metadata).
		if crmLinks != nil && cfg != nil && cfg.Treasury.InternalServiceKey != "" {
			api.With(requireServiceKey(cfg.Treasury.InternalServiceKey)).Get("/s2s/{tenant}/crm-links/{contactID}", crmLinks.ServeHTTP)
		}
		if lh != nil && cfg != nil && cfg.Treasury.InternalServiceKey != "" {
			s2sKey := requireServiceKey(cfg.Treasury.InternalServiceKey)
			api.With(s2sKey).Post("/s2s/dispatch/{tenant}/tasks", lh.S2SCreateTask)
			api.With(s2sKey).Get("/s2s/dispatch/{tenant}/riders", lh.S2SListRiders)
			api.With(s2sKey).Post("/s2s/dispatch/{tenant}/tasks/{taskId}/assign", lh.S2SAssignTask)
			api.With(s2sKey).Post("/s2s/dispatch/{tenant}/tasks/outlet", lh.S2SSetTaskOutlet)
			// Live rider position and ETA for ordering's customer order tracker.
			api.With(s2sKey).Get("/s2s/dispatch/{tenant}/tasks/{taskId}/tracking", lh.S2SGetTaskTracking)
			api.With(s2sKey).Post("/s2s/dispatch/{tenant}/tasks/{taskId}/rate", lh.S2SRateRider)
		}
		// Delivery quotes and coverage for checkout in ordering, pos and any other service.
		if zh != nil && cfg != nil && cfg.Treasury.InternalServiceKey != "" {
			s2sKey := requireServiceKey(cfg.Treasury.InternalServiceKey)
			api.With(s2sKey).Post("/s2s/zones/{tenant}/quote", zh.S2SQuote)
			api.With(s2sKey).Get("/s2s/zones/{tenant}/coverage", zh.S2SCoverage)
		}

		api.Route("/{tenant}", func(tenant chi.Router) {
			tenant.Use(httpware.TenantV2(httpware.TenantConfig{
				ClaimsExtractor: func(ctx context.Context) (tenantID, tenantSlug string, isPlatformOwner bool, ok bool) {
					claims, found := authclient.ClaimsFromContext(ctx)
					if !found {
						return "", "", false, false
					}
					return claims.TenantID, claims.GetTenantSlug(), claims.IsPlatformOwner, true
				},
				URLParamFunc: chi.URLParam,
				Required:     true,
			}))

			// Optional outlet context — extracts X-Outlet-ID if present
			tenant.Use(appmw.OutletContext)

			// Resolve the URL tenant slug to its UUID after TenantV2: when only the slug is known
			// (fresh DB) and when a platform owner opens another tenant (see resolveURLTenant).
			if idSvc != nil {
				tenant.Use(resolveURLTenant(idSvc.ResolveTenantSlug))
			}

			if idSvc != nil {
				idHandler := handlers.NewIdentityHandler(idSvc, rbacSvc)
				// Service-level auth/me: returns logistics RBAC role + permissions (Trinity Layer 3)
				tenant.Route("/auth", func(authR chi.Router) {
					authR.Get("/me", idHandler.GetAuthMe)
				})
				// Rider-specific profile (used by rider-app)
				tenant.Route("/riders", func(riders chi.Router) {
					riders.Get("/me", idHandler.GetMe)
					riders.Patch("/me/profile", idHandler.UpdateProfile)
				})
			}

			if zh != nil {
				// Public, per-IP throttled: customer maps and checkout call these as guests.
				publicGeo := limiter.Middleware(ratelimit.ValueKey("geo", ratelimit.ClientIP), 120, time.Minute)
				tenant.Route("/zones", func(zoneR chi.Router) {
					// Coverage and quote are the only public reads; the list and one zone carry
					// drafts and admin notes, so they need zones.view (see isPublicGuestRead).
					zoneR.With(publicGeo).Get("/coverage", zh.Coverage)
					zoneR.With(publicGeo).Get("/quote", zh.Quote)
					zoneR.Group(func(read chi.Router) {
						if rbacSvc != nil {
							read.Use(appmw.RequirePermission(rbacSvc, rbac.PermZoneView))
						}
						read.Get("/", zh.ListZones)
						read.Get("/{zoneId}", zh.GetZone)
					})
					zoneR.Group(func(mut chi.Router) {
						if rbacSvc != nil {
							mut.Use(appmw.RequirePermission(rbacSvc, rbac.PermZoneManage))
						}
						mut.Post("/", zh.CreateZone)
						mut.Post("/outlets/refresh", zh.RefreshOutlets)
						mut.Patch("/{zoneId}", zh.UpdateZone)
						mut.Delete("/{zoneId}", zh.DeleteZone)
					})
				})
				tenant.Route("/delivery-policy", func(polR chi.Router) {
					if rbacSvc != nil {
						polR.With(appmw.RequirePermission(rbacSvc, rbac.PermZoneManage)).Get("/suggest-fee", zh.SuggestFee)
						polR.With(appmw.RequirePermission(rbacSvc, rbac.PermZoneView)).Get("/", zh.GetPolicy)
						polR.With(appmw.RequirePermission(rbacSvc, rbac.PermPricingManage)).Put("/", zh.SavePolicy)
						polR.With(appmw.RequirePermission(rbacSvc, rbac.PermPricingManage)).Delete("/", zh.ResetPolicy)
					} else {
						polR.Get("/suggest-fee", zh.SuggestFee)
						polR.Get("/", zh.GetPolicy)
						polR.Put("/", zh.SavePolicy)
						polR.Delete("/", zh.ResetPolicy)
					}
				})
			}

			if rh != nil {
				tenant.Route("/routing", func(routeR chi.Router) {
					routeR.Use(appmw.RequireRateLimit(quota, "routing_requests_per_month", cfg.Subscriptions.ServiceURL+"/upgrade"))
					// Basic route/ETA stay open (used by guest checkout). The multi-stop
					// matrix optimisation is the premium "route_optimisation" surface.
					routeR.Get("/route", rh.GetRoute)
					routeR.Get("/eta", rh.GetETA)
					routeR.With(appmw.RequireFeature(consts.FeatureRouteOptimisation, cfg.Subscriptions.ServiceURL+"/upgrade")).
						Post("/matrix", rh.GetMatrix)
					routeR.Get("/isochrone", rh.GetIsochrone)
					routeR.Get("/health", rh.HealthCheck)
					// Place search and reverse lookup proxy (public, per-IP throttled).
					if zh != nil {
						geocodeLimit := limiter.Middleware(ratelimit.ValueKey("geocode", ratelimit.ClientIP), 60, time.Minute)
						routeR.With(geocodeLimit).Get("/geocode/search", zh.GeocodeSearch)
						routeR.With(geocodeLimit).Get("/geocode/reverse", zh.GeocodeReverse)
					}
				})
			}

			if th != nil {
				tenant.Route("/tracking", func(trackR chi.Router) {
					// Live GPS rider tracking is a premium feature. Customer-facing order
					// tracking uses the public /api/v1/track/{code} endpoint, which is unaffected.
					trackR.Use(appmw.RequireFeature(consts.FeatureLiveTracking, cfg.Subscriptions.ServiceURL+"/upgrade"))
					trackR.Use(appmw.RequireRateLimit(quota, "live_tracking_requests_per_month", cfg.Subscriptions.ServiceURL+"/upgrade"))
					if telH != nil {
						telH.RegisterFleetTrackingRoute(trackR)
					}
					if fleetWSH != nil {
						trackR.Get("/fleet/ws", fleetWSH.ServeFleetWS)
					}

				})
			}

			if notifH != nil {
				tenant.Route("/notifications", func(notifR chi.Router) {
					// The operations feed (new jobs, failures, SLA) is for dispatchers and admins.
					if rbacSvc != nil {
						notifR.Use(appmw.RequirePermission(rbacSvc, rbac.PermTaskView))
					}
					notifR.Get("/", notifH.List)
					notifR.Get("/stream", notifH.StreamNotifications)
					notifR.Patch("/{id}/read", notifH.MarkRead)
					notifR.Post("/mark-all-read", notifH.MarkAllRead)
				})
				// The rider's own inbox (no permission: scoped to the caller's fleet membership).
				tenant.Route("/riders/me/notifications", func(mine chi.Router) {
					mine.Get("/", notifH.ListMine)
					mine.Get("/stream", notifH.StreamMine)
					mine.Patch("/{id}/read", notifH.MarkMineRead)
					mine.Post("/mark-all-read", notifH.MarkAllMineRead)
				})
			}

			// Single-use ticket for the WebSocket and SSE streams (see appmw.StreamTickets).
			if tickets != nil {
				tenant.Post("/stream-ticket", tickets.IssueHandler)
			}

			// Media upload (tenant-scoped so the rider-app path /{slug}/media/upload works)
			tenant.Post("/media/upload", mediaHandler.Upload)

			if rbacH != nil && rbacSvc != nil {
				rbacH.RegisterRoutes(tenant, appmw.RequirePermission(rbacSvc, rbac.PermConfigManage))
			}

			if serviceConfigH != nil {
				var manageConfig func(http.Handler) http.Handler = func(h http.Handler) http.Handler { return h }
				if rbacSvc != nil {
					manageConfig = appmw.RequirePermission(rbacSvc, rbac.PermConfigManage)
				}
				serviceConfigH.RegisterTenantRoutes(tenant, manageConfig)
			}

			if earningsH != nil {
				if rbacSvc != nil {
					earningsH.SetPricingGate(appmw.RequirePermission(rbacSvc, rbac.PermPricingManage))
					// Statements and payouts are a tier 2 feature (rider_payouts).
					payouts := appmw.RequireFeature(consts.FeatureRiderPayouts, cfg.Subscriptions.ServiceURL+"/upgrade")
					earnView := appmw.RequirePermission(rbacSvc, rbac.PermEarningsView)
					earnManage := appmw.RequirePermission(rbacSvc, rbac.PermEarningsManage)
					earningsH.SetGates(
						func(next http.Handler) http.Handler { return payouts(earnView(next)) },
						func(next http.Handler) http.Handler { return payouts(earnManage(next)) },
					)
				}
				earningsH.RegisterRoutes(tenant)
			}

			if telH != nil {
				telH.RegisterRoutes(tenant)
			}

			if shipmentH != nil {
				shipmentH.RegisterRoutes(tenant)
			}

			if shiftH != nil {
				// Shift schedule: dispatchers and admins. Riders go online through /riders/me/shift.
				// The schedule is a tier 2 feature (rider_shifts); going online is not gated.
				shiftFeature := appmw.RequireFeature(consts.FeatureRiderShifts, cfg.Subscriptions.ServiceURL+"/upgrade")
				if rbacSvc != nil && lh != nil {
					view := appmw.RequirePermission(rbacSvc, rbac.PermFleetView)
					manage := appmw.RequirePermission(rbacSvc, rbac.PermTaskManage)
					shiftH.SetGates(
						func(next http.Handler) http.Handler { return shiftFeature(view(next)) },
						func(next http.Handler) http.Handler { return shiftFeature(manage(lh.DispatcherOnly(next))) },
					)
				}
				shiftH.RegisterRoutes(tenant)
			}

			if analyticsH != nil {
				// Driver/fleet performance analytics are a premium surface.
				tenant.Group(func(ag chi.Router) {
					ag.Use(appmw.RequireAnyFeature(cfg.Subscriptions.ServiceURL+"/upgrade", consts.FeatureDriverAnalytics, consts.FeaturePerformanceReports))
					// Operations analytics are for dispatchers and admins, not every user.
					if rbacSvc != nil {
						ag.Use(appmw.RequirePermission(rbacSvc, rbac.PermTaskView))
					}
					analyticsH.RegisterRoutes(ag)
				})
			}

			if analyticsH.HasRecap() {
				// Year in Review: free on every plan, behind the year_recap feature key.
				recapFeature := appmw.RequireAnyFeature(cfg.Subscriptions.ServiceURL+"/upgrade", consts.FeatureYearRecap)
				tenant.Group(func(rg chi.Router) {
					rg.Use(recapFeature)
					if rbacSvc != nil {
						rg.Use(appmw.RequirePermission(rbacSvc, rbac.PermTaskView))
					}
					analyticsH.RegisterRecapRoutes(rg)
				})
				// The rider's own year is open to every rider, like /riders/me/tasks.
				tenant.With(recapFeature).Get("/riders/me/recap", analyticsH.GetMyRecap)
			}

			if lh != nil {
				// Rider self-service: JWT-resolved tasks for the current fleet member.
				// Registered next to the other /riders/me/* routes (earnings).
				tenant.Get("/riders/me/tasks", lh.ListMyTasks)
				// Online and offline: the rider's shift (started from their schedule or open-ended).
				tenant.Get("/riders/me/shift", lh.GetMyShift)
				tenant.Post("/riders/me/shift/online", lh.GoOnline)
				tenant.Post("/riders/me/shift/offline", lh.GoOffline)
				// Open jobs riders can take themselves (logistics.rider_self_claim_enabled).
				// Ownership is the caller's own fleet membership, so no task-manage permission.
				tenant.Get("/riders/me/open-tasks", lh.ListOpenJobs)
				tenant.Post("/riders/me/tasks/{taskId}/claim", lh.ClaimJob)
				tenant.Post("/riders/me/tasks/{taskId}/per-diem", lh.RaiseMyPerDiem)
				// Hand a job back before pickup; it goes to the next rider.
				tenant.Post("/riders/me/tasks/{taskId}/decline", lh.DeclineJob)
				// The customer cannot find the delivery code: ask the dispatcher to confirm.
				tenant.Post("/riders/me/tasks/{taskId}/confirmation-help", lh.RequestConfirmationHelp)
				// Cash on delivery the rider holds until it is handed in at the outlet.
				tenant.Get("/riders/me/cash", lh.GetMyCash)
				// The rider renews the insurance of their linked vehicle (reactivates it).
				tenant.Put("/riders/me/vehicle/insurance", lh.RecordMyVehicleInsurance)
				tenant.Route("/cash/riders", func(cashR chi.Router) {
					if rbacSvc != nil {
						cashR.Use(appmw.RequirePermission(rbacSvc, rbac.PermTaskManage))
					}
					// Riders hold tasks.manage too; they must not record their own hand-in.
					cashR.Use(lh.DispatcherOnly)
					cashR.Get("/", lh.ListCashWithRiders)
					cashR.Post("/{memberId}/remit", lh.RecordCashRemittance)
				})

				tenant.Route("/tasks", func(taskR chi.Router) {
					// Read-only task access. The board list is for dispatchers; riders read their
					// own jobs (riders/me/tasks) and a single task only when they hold it or could
					// claim it (checked in GetTask/GetPoD).
					taskR.With(lh.DispatcherOnly).Get("/", lh.ListTasks)
					taskR.Get("/{taskId}", lh.GetTask)
					taskR.Get("/{taskId}/pod", lh.GetPoD)
					taskR.Get("/{taskId}/tracking", lh.GetTaskTracking)
					if sseH != nil {
						taskR.Get("/{taskId}/stream", sseH.StreamTask)
					}

					// Mutations: require task management permission
					taskR.Group(func(mut chi.Router) {
						if rbacSvc != nil {
							mut.Use(appmw.RequirePermission(rbacSvc, rbac.PermTaskManage))
						}
						// Riders work their own jobs here (ownership checked in the handlers).
						mut.Patch("/{taskId}/status", lh.UpdateTaskStatus)
						mut.Post("/{taskId}/pod", lh.SubmitPoD)
						// Per diem for staff riders, raised in erp-api payroll.
						mut.Post("/{taskId}/per-diem", lh.RaisePerDiem)
						// Dispatcher actions.
						mut.Group(func(disp chi.Router) {
							disp.Use(lh.DispatcherOnly)
							disp.Post("/", lh.CreateTask)
							disp.Post("/{taskId}/assign", lh.AssignTask)
							disp.Post("/{taskId}/unassign", lh.UnassignTask)
							disp.Post("/{taskId}/cancel", lh.CancelTask)
							// "Nearest rider" is auto-dispatch: a tier 2 feature.
							disp.With(appmw.RequireFeature(consts.FeatureAutoDispatch, cfg.Subscriptions.ServiceURL+"/upgrade")).Post("/{taskId}/dispatch", lh.DispatchTask)
							disp.Post("/{taskId}/rate", lh.RateRider)
							// Mark delivered without the customer's code (admins; reason required).
							if rbacSvc != nil {
								disp.With(appmw.RequirePermission(rbacSvc, rbac.PermTaskOverride)).Post("/{taskId}/override-delivered", lh.OverrideDelivered)
							}
						})
					})
				})

				tenant.Route("/fleet", func(fleetR chi.Router) {
					// Read-only fleet access
					// Rider names, phones and KYC are for the fleet's managers, not every user.
					fleetView := func(h http.HandlerFunc) http.Handler {
						if rbacSvc == nil {
							return h
						}
						return appmw.RequirePermission(rbacSvc, rbac.PermFleetView)(h)
					}
					fleetR.Method(http.MethodGet, "/", fleetView(lh.GetFleet))
					fleetR.Method(http.MethodGet, "/members", fleetView(lh.ListMembers))
					fleetR.Method(http.MethodGet, "/members/{memberId}", fleetView(lh.GetMember))
					fleetR.Method(http.MethodGet, "/vehicles", fleetView(lh.ListVehicles))

					// Mutations: require fleet management permission + the rider_management
					// subscription feature (cross-service tenants with only basic_logistics_access
					// can receive delivery assignments but cannot manage their own fleet).
					fleetR.Group(func(mut chi.Router) {
						if rbacSvc != nil {
							mut.Use(appmw.RequirePermission(rbacSvc, rbac.PermFleetManage))
						}
						mut.Use(appmw.RequireFeature(consts.FeatureRiderManagement, cfg.Subscriptions.ServiceURL+"/upgrade"))
						mut.Post("/members", lh.InviteMember)
						mut.Post("/members/onboard", lh.OnboardRider)
						mut.Post("/members/{memberId}/approve", lh.ApproveMember)
						mut.Post("/members/{memberId}/suspend", lh.SuspendMember)
						mut.Post("/members/{memberId}/reject", lh.RejectMember)
						mut.Post("/members/{memberId}/vehicle", lh.AssignVehicle)
						mut.Put("/members/{memberId}/employment", lh.SetMemberEmployment)
						mut.Patch("/members/{memberId}", lh.UpdateMemberDetails)
						mut.Delete("/members/{memberId}", lh.DeleteMember)
						mut.Post("/members/batch", lh.BatchInviteMembers)
						mut.Post("/vehicles", lh.CreateVehicle)
						mut.Patch("/vehicles/{vehicleId}", lh.UpdateVehicle)
						mut.Put("/vehicles/{vehicleId}/insurance", lh.RecordVehicleInsurance)
						mut.Get("/vehicles/cost-accounts", lh.VehicleCostAccounts)
						mut.Get("/vehicles/{vehicleId}/costs", lh.VehicleCosts)
						mut.Post("/vehicles/{vehicleId}/costs", lh.AddVehicleCost)
						mut.Delete("/vehicles/{vehicleId}", lh.DeleteVehicle)
					})
				})
			}
		})
	})

	return r
}

// isStreamTicketPath matches POST /api/v1/{tenant}/stream-ticket.
func isStreamTicketPath(path string) bool {
	return strings.HasSuffix(path, "/stream-ticket")
}

// requireServiceKey guards S2S routes with the shared INTERNAL_SERVICE_KEY: one constant-time
// check that answers 401 when the key is missing or wrong, and always when unset.
func requireServiceKey(expected string) func(http.Handler) http.Handler {
	return httpware.RequireServiceKey(expected)
}
