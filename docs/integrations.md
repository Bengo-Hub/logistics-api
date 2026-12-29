# Logistics API — Integrations

**Service**: logistics-api (Go)  
**Canonical data ownership**: See **shared-docs/CROSS-SERVICE-DATA-OWNERSHIP.md** for the cross-service entity ownership matrix and reference-only rules.

---

## Overview

Logistics-api owns **fleets, riders (fleet members), vehicles, tasks, routes, proof of delivery, and telemetry**. It does **not** own orders, users, tenants, inventory, or payments; it references them by ID and consumes events or REST from other services.

---

## Inbound: Ordering-Backend (Cafe / Online Orders)

**How ordering-backend integrates with logistics-api:**

| Flow | Mechanism | Description |
|------|------------|-------------|
| **Create delivery task** | REST `POST /api/v1/{tenant}/tasks` | When an order is ready for delivery, ordering-backend calls logistics-api to create a task. Payload includes `external_reference` (order ID), pickup/dropoff locations, customer contact, instructions. |
| **Webhook callbacks** | HTTP `POST /api/v1/webhooks/logistics` (on ordering-backend) | Logistics-api does **not** call ordering-backend; instead, logistics-api publishes NATS events (`logistics.task.assigned`, `logistics.task.completed`, etc.). Ordering-backend **receives webhooks from logistics** (or subscribes to NATS) to update its local `order_assignments` (e.g. rider_id, status). |
| **Event-driven task creation** | NATS `ordering.order.ready` or `cafe.order.ready` | Logistics-api subscribes to order-ready events and can create a task when an order is ready for delivery. Ordering-backend may also create the task via REST (see plan/integrations in ordering-backend). |
| **Tracking & PoD** | REST `GET /api/v1/{tenant}/tracking/task/{taskId}`, `GET .../deliveries/{taskId}/proof` | Ordering-backend (or ordering-frontend) calls logistics-api to get live rider location and proof of delivery. |

**Data ownership:** Ordering-backend stores only `order_assignments.logistics_task_id` and `order_assignments.rider_id` (references). All task, rider, fleet, and PoD data are owned by logistics-api.

---

### Delivery quotes (added 2026-10-09)

Ordering no longer prices deliveries itself. At checkout it calls `POST /api/v1/s2s/zones/{tenant}/quote` with the drop-off pin and outlet, charges the returned fee, and sends `delivery_zone_id`, `delivery_zone_name` and `distance_km` in `ordering.order.ready`. Customer UIs use the public coverage, quote and geocode endpoints. Full contract in `docs/delivery-zones.md`.

### POS till deliveries (added 2026-10-10)

pos-api prices a till delivery the same way. The terminal's delivery panel lists the tenant's areas (`GET /s2s/zones/{tenant}/coverage` through pos-api's `/pos/delivery-areas`), shows the fee from `/pos/delivery-quote`, and on save pos-api re-quotes the pin and charges the fee as `charges.shipping` (snapshot in `metadata.delivery_quote`). pos-api keeps no fee tables.

## Outbound: ERP-API (staff riders, added 2026-10-10)

Riders are either `freelance` (paid per delivery from pricing rules) or `staff` (employees on erp-api payroll), stored in `fleet_members.metadata.employment` and set from the add-rider form or `PUT /{tenant}/fleet/members/{id}/employment`. Staff riders earn nothing per task unless `per_task_earnings` is set.

Salary and per diem belong to erp-api. When a staff rider completes a task, logistics calls `POST {ERP_SERVICE_URL}/api/v1/hrm/claims/external` (X-API-Key + X-Tenant-ID) with the rider's auth user id, trip distance, start and end, and `source_key = logistics:task:<id>:per_diem`. erp-api applies its `hrm.per_diem_policy` (daily rate, job group rates, minimum distance, max days), creates a normal expense claim for HR approval and payroll, or answers 422 (`not_an_employee`, `per_diem_disabled`, `not_eligible`). The outcome is kept on the task as `metadata.per_diem_claim`. Admins (`POST /{tenant}/tasks/{id}/per-diem`) and the rider (`POST /{tenant}/riders/me/tasks/{id}/per-diem`) can raise it again, with the number of days for a multi-day trip; erp-api returns the existing claim for the same task.

A staff rider follows their employee record (2026-12-29). The consumer `logistics-service-employee-upserted` reads `erp.employee.upserted`: when `terminated` or `deleted` is true the rider is suspended and gets no more jobs (`fleet.FollowEmployee`). The mark `metadata.suspended_by_exit` brings the rider back when the person is on staff again. A rider somebody suspended by hand stays suspended, a rider an admin activated after the exit stays active, and freelance riders are not touched.

## Who logistics serves: subscription and fleet gates (2026-10-11)

Two checks, each in one place:

1. **Subscription.** A tenant whose plan does not cover logistics (subscriptions-api `active_service_tags` has no `logistics`; a 404 means no subscription) is never provisioned here. `tenant.Syncer` refuses it for on-the-fly provisioning (the user gets `403 {"code":"logistics_not_in_plan"}`, platform owners excepted) and for auth user events; the auth tenant-event mirror skips it. Exempt, demo and service-charge tenants pass; a subscriptions-api outage fails open.
2. **Active fleet.** Tasks from other services (ordering `order.ready`, inventory `transfer.created`, `POST /s2s/dispatch/{tenant}/tasks` from the POS and others) need the plan check above and at least one active rider, staff or freelance (`tasks.Service.intakeAllowed`, inside `CreateTask`/`CreateTaskFromOrder`). Consumers ack and skip; S2S callers get `409` with `logistics_not_in_plan` or `no_active_fleet`, which pos-api shows to the cashier. Dispatcher-made jobs are not gated. The fleet answer is cached for two minutes and dropped whenever a rider is activated, suspended, rejected or removed.

Plan features alone are not used (every PowerSuite tier carries `basic_logistics_access`), nor `active_products` (no logistics row for tenants whose main plan grants it).

## Modules by use case (updated 2026-10-11)

`/auth/me` returns `enabled_modules` from `consts.UseCaseModules`, keyed on the tenant's auth-api use case: hospitality and quick service get the delivery set (riders, dispatch, tracking, pricing, rider pay, vehicles, shifts, reports); retail, warehouse and manufacturing add distribution; pharmacy and hospital add distribution and cold chain; logistics and distribution get every module; ISP, hotspot, services, library, property, FBO and weighbridge tenants see only the dashboard, settings and roles. A tenant override (`logistics.enabled_modules`, platform owners) still wins, and an unknown use case keeps every module.

## Inbound: Auth-Service

- **JWT validation**: All protected routes require a valid Bearer token from auth-service (JWKS).
- **Tenant / user identity**: Logistics does not store users or tenants; it uses `tenant_id` and `user_id` from JWT and syncs tenant metadata via `auth.tenant.created` / `auth.tenant.updated` into `tenant_sync_events`.
- **Fleet members**: `fleet_members.user_id` is a reference to auth-service user. Rider onboarding uses auth-service for login; logistics stores only rider-specific data (vehicle, documents, KYC).
- **Role sync to the SSO (2026-12-03)**: at every start, in the background, `internal/rolesync` pushes the system roles to `POST {AUTH_SERVICE_URL}/api/v1/s2s/roles/sync` (`X-API-Key: INTERNAL_SERVICE_KEY`) as one complete catalogue, scope `logistics`, with permission codes: `logistics_admin` (every permission code, read from the database), `dispatcher` and `driver`. `rbac.SystemRoleForSSO` maps `logistics_admin` back to the local `admin` role. Failures retry with exponential backoff and jitter (6 attempts, 15 s per call, delays capped at 2 minutes), then give up with an error log; startup never waits. Logistics has no role editing API, so the startup push keeps auth current.
- **Unused roles**: `GET /{tenant}/rbac/roles/unused` (config.manage) is a read-only report of custom roles nobody holds in any tenant (roles are platform-wide). System roles are never listed; nothing is deleted.

---

## Inbound: Inventory, POS, Notifications, Treasury

- **Inventory**: Webhooks `inventory.transfer.created`, `inventory.transfer.completed`; REST for availability (e.g. zone/branch) when needed for dispatch. See plan.md §2.5.
- **POS**: Webhooks `pos.order.ready`, `pos.order.handoff` for pickup/curbside flows.
- **Notifications**: Outbound only — logistics publishes events that notifications-api consumes for customer ETA and SLA alerts.
- **Treasury**: REST for payouts; events `treasury.payout.completed`, `treasury.expense.approved`. See plan.md §2.5.
- **Treasury, vehicle costs (2026-12-29)**: `platform/treasury` calls `GET /api/v1/s2s/{tenant}/cost-centers/costs`, `POST /api/v1/s2s/{tenant}/expenses` and `GET /api/v1/s2s/{tenant}/bank-accounts` with the internal service key. Amounts stay in treasury; see "Vehicle costs and vans that sell" in `onboarding-flows.md`.

---

## Outbound: Events (NATS)

**Published by logistics-api (via outbox):**

| Event | When | Consumers |
|-------|------|-----------|
| `logistics.task.created` | Task created | Ordering-backend, notifications |
| `logistics.task.assigned` | Rider assigned | Ordering-backend (updates order_assignment) |
| `logistics.task.accepted` | Rider accepted | Ordering-backend |
| `logistics.task.en_route` | Rider en route | Ordering-backend, notifications (ETA) |
| `logistics.task.completed` | Delivery completed | Ordering-backend, notifications |
| `logistics.task.cancelled` | Task cancelled | Ordering-backend |
| `logistics.route.updated` | ETA/route updated | Ordering-backend, notifications |
| `logistics.fleet.vehicle_saved` | A vehicle of the business is added or changed (`vehicle_id`, `ref`, `code`, `name`) | Treasury (opens or renames its cost centre) |
| `logistics.fleet.vehicle_deleted` | A vehicle of the business is deleted (same payload) | Treasury (closes its cost centre) |

These task events carry the customer keys below (`withCustomer` in
`internal/modules/tasks/customer.go`, serialised by `TaskEventData.toMap` in
`internal/platform/events/publisher.go`), each only when known:

- `logistics.task.created` (`createTask`)
- `logistics.task.assigned` (`publishAssigned`)
- `logistics.task.unassigned` (`releaseTask`)
- `logistics.task.cancelled` (`CancelTask`)
- `logistics.task.completed` (`completeDelivery`)
- every status event `UpdateStatusAs` publishes as `logistics.task.<status>`: `accepted`,
  `en_route_pickup`, `arrived_pickup`, `picked_up`, `en_route_dropoff`, `en_route`,
  `arrived_dropoff`, `failed`, `delivered`

`logistics.task.sla_breached` (`sla_monitor.go`) and `logistics.task.eta_updated`
(`dispatch/eta.go`) do not carry them.

| Key | Meaning |
|-----|---------|
| `crm_contact_id` | The customer's CRM (marketflow) contact. Sent alone for a CRM-linked customer; notifications-api looks the contact up. Only a valid UUID is kept on the task. |
| `customer_email`, `customer_name`, `customer_phone` | What the source order supplied, sent only when there is no `crm_contact_id`. |
| `estimated_arrival` | When the order is due at the customer (RFC3339, UTC): the requested drop-off time, else the SLA due time. Sent only while that time is still in the future. |
| `rider_name`, `rider_phone` | The rider holding the task, on `task.assigned` and on `task.en_route_dropoff` / `task.en_route`. |
| `delivered_at` | When the order was handed over (RFC3339, UTC), on `task.completed` and `task.delivered`. |
| `failure_reason` (and `reason`) | Why a delivery failed or was cancelled. |
| `proof_photo`, `delivered_via`, `recipient_name`, `code_verified` | How the delivery was proven, on `task.completed`. |

Logistics keeps no customer table. Ordering owns the order and its customer and the CRM owns
customer identity, so the customer's `crm_contact_id`, `customer_email`, `customer_name` and
`customer_phone` are kept in the task's existing `metadata` (from `ordering.order.ready`, or from
the `customer_*` / `crm_contact_id` fields of `POST .../tasks`). The task API never returns
`customer_email` or `crm_contact_id` (`secretTaskMetadataKeys` in `internal/http/handlers/task_dto.go`);
riders work from the drop-off step's name and phone. `ordering.order.ready` does not send
`crm_contact_id` yet, so ordering tasks carry the order's email, name and phone.

**Consumed by logistics-api:**

| Event | Action |
|-------|--------|
| `ordering.order.ready` / `cafe.order.ready` | Create delivery task from order (if not already created via REST) |
| `auth.user.created` | Optionally create fleet member if rider role |
| `auth.tenant.created` / `auth.tenant.updated` | Initialize/update tenant metadata |
| `auth.outlet.created` | Register outlet for task steps |
| `crm.contact.deleted` / `crm.contact.updated` | I remove `crm_contact_id` and the customer name, phone and email copies from every task naming a deleted contact; on an update I read the contact back from marketflow (`MARKETFLOW_API_URL`) and either drop those copies when it is erased or refresh the ones a task holds; on a delete or an erasure I also clear the drop-off step's contact name and phone, but only on finished tasks (delivered, completed, cancelled, failed, returned) so a rider mid-delivery can still call the customer; and marketflow's erasure check asks `GET /api/v1/s2s/{tenant}/crm-links/{contactID}` (service key, unknown tenant 404) whether any task still holds the contact. |

---

## Module Enablement System (Added 2026-05-28)

Logistics-api serves three distinct business use cases. Module gating controls which features are visible per tenant.

### Use Cases & Default Module Sets

| `use_case` | Default Modules |
|------------|----------------|
| `courier` | `dashboard`, `fleet`, `dispatch`, `tracking`, `analytics`, `earnings`, `vehicles`, `settings`, `rbac` |
| `delivery` | `dashboard`, `fleet`, `dispatch`, `tracking`, `analytics`, `earnings`, `pricing`, `settings`, `rbac` |
| `distribution` | `dashboard`, `fleet`, `dispatch`, `tracking`, `distribution`, `cold_chain`, `smart_locks`, `analytics`, `earnings`, `vehicles`, `settings`, `rbac` |

### Module Resolution in `/auth/me`

The `GET /{tenant}/auth/me` response now includes:

```json
{
  "enabled_modules": ["dashboard", "fleet", "dispatch", "tracking", ...],
  "use_case": "courier"
}
```

`permissions` lists every logistics permission for tenant `admin`/`superuser` tokens and platform owners (the same rule `RequirePermission` applies), so tenant admins need no logistics role row. Role grants under `/{tenant}/rbac/assignments` require `logistics.config.manage`.

**Resolution order:**
1. Explicit `ServiceConfig` override (`key = "logistics.enabled_modules"`, stored as JSON array)
2. `use_case` defaults from `consts/modules.go`
3. All modules (platform owner / fallback)

Platform admins can override modules via `PUT /{tenant}/service-config` with `{"key": "logistics.enabled_modules", "value": ["module1", "module2"]}`.

### Analytics KPI Endpoint (Added 2026-05-28)

`GET /{tenant}/analytics/kpis?period=today|7d|30d`

Returns computed KPIs:

```json
{
  "period": "7d",
  "total_tasks": 120,
  "pending_tasks": 5,
  "active_tasks": 8,
  "completed_tasks": 100,
  "failed_tasks": 4,
  "cancelled_tasks": 3,
  "on_time_percent": 91.7,
  "active_riders": 12,
  "total_riders": 18,
  "utilization_percent": 66.7,
  "avg_delivery_minutes": 32.4
}
```

### Year in Review (Added 2026-12-24)

The business's delivery year, and each rider's own year, in the shared `httpware/recap` shape that the shared-ui-lib `RecapPanel` renders. It is free on every plan behind the `year_recap` feature key.

| Endpoint | Who | Returns |
|----------|-----|---------|
| `GET /{tenant}/recap?year=` | dispatchers and admins (`logistics.tasks.view`) | deliveries, on-time share, average time, distance, top zone, busiest month, weekday and hour, riders, growth on last year |
| `GET /{tenant}/recap/launcher` | same | the recap the dashboard banner promotes now, or null outside the season |
| `POST /{tenant}/recap/refresh` `{"year":2026}` | same | 202 `{"status":"computing"}`, or 429 with `Retry-After` inside the refresh cooldown |
| `GET /{tenant}/riders/me/recap?year=` | the signed-in rider | their deliveries, distance, on-time share, rating and busiest day, or null when staff recaps are off |

A year opens on `provisional_from` (1 December) as "so far" and becomes final on 1 January; past years stay viewable. Delivered means status delivered or completed, on time means proof of delivery captured by the SLA due time, and a rider is credited only for jobs whose assignment they kept (not declined or unassigned), the same rules as the analytics endpoints.

Nothing is stored. Each read runs SQL aggregates over tasks, assignments, proofs of delivery and rider ratings (`internal/modules/yearrecap/queries.go`) and caches the result in Redis: a running year for the refresh cooldown, a finished year for 24 hours. Settings come from the built-in defaults, then `RECAP_DEFAULTS`, then the platform `service_configs` row `year_recap`, then the tenant's row (timezone, fiscal start, staff recaps on or off, cooldown).

---

## Map Services Integration (Valhalla + TileServer)

Logistics-api wraps the self-hosted Valhalla routing engine with Redis caching, provider fallback, and tenant-scoped rate limiting. The map tile server (TileServer-GL) serves OpenStreetMap vector tiles to all frontends via `@bengo-hub/maps`.

### Routing API Endpoints (via logistics-api)

All routing endpoints require authentication and are scoped to the tenant's subscription plan rate limits.

| Endpoint | Method | Description | Rate Limit Key |
|----------|--------|-------------|----------------|
| `/{tenant}/routing/route` | GET | Route between two points (ETA + distance + polyline) | `routing_requests_per_day` |
| `/{tenant}/routing/eta` | GET | ETA in minutes + distance in km | `routing_requests_per_day` |
| `/{tenant}/routing/matrix` | POST | N×M distance/duration matrix | `routing_requests_per_day` |
| `/{tenant}/routing/isochrone` | GET | Reachability polygon (time-based) | `routing_requests_per_day` |
| `/{tenant}/routing/health` | GET | Routing provider health status | — |

**Query parameters** (route/eta): `from_lat`, `from_lng`, `to_lat`, `to_lng`
**Query parameters** (isochrone): `lat`, `lng`, `time_minutes` (default 15)
**Request body** (matrix): `{"origins": [{"lat":..,"lng":..}], "destinations": [{"lat":..,"lng":..}]}`

### Public Tracking Endpoint

| Endpoint | Method | Auth | Description |
|----------|--------|------|-------------|
| `/api/v1/track/{trackingCode}` | GET | None | Public order/delivery tracking by waybill or tracking code |

Returns: status, status_history timeline, rider info, pickup/dropoff locations, `live_tracking_available` flag.

### Infrastructure

| Component | Internal URL | External URL |
|-----------|-------------|--------------|
| Valhalla | `http://valhalla.logistics.svc.cluster.local:8002` | `https://routing.codevertexafrica.com` |
| TileServer | `http://tileserver.logistics.svc.cluster.local:8080` | `https://tiles.codevertexafrica.com` |

### Rate Limiting (per tenant subscription plan)

Limits come from the token (`subscription_limits`) and count per calendar month (shared-ratelimit `NewMonthlyQuota`). The keys match the subscriptions catalog:

| Limit | Tier 1 | Tier 2 | Tier 3 |
|---------|---------|--------|--------------|
| `routing_requests_per_month` | 100 | 500 | Unlimited |
| `live_tracking_requests_per_month` | none (feature is tier 3) | none (feature is tier 3) | Unlimited |

Live GPS tracking (`live_tracking`: fleet map, WebSocket streams) and route optimisation are tier 3 features. When a limit is reached the API returns `HTTP 429` with `X-RateLimit-*` headers, `Retry-After` until the month resets, and an upgrade URL.

### Frontend Integration (@bengo-hub/maps)

All frontends use the shared `@bengo-hub/maps` NPM package (MapLibre GL JS) which connects to:
- **TileServer** for map rendering (vector tiles)
- **Logistics-API** routing endpoints for directions, ETA, distance

---

## Configuration

| Variable | Description |
|---------|-------------|
| `AUTH_SERVICE_URL` | Auth-service base URL (JWKS, tenant sync) |
| `NATS_URL` | NATS JetStream for event publish/subscribe |
| `ROUTING_PRIMARY_URL` | Valhalla URL (default: `http://valhalla.logistics.svc.cluster.local:8002`) |
| `ROUTING_CACHE_TTL` | Route cache TTL (default: `5m`) |
| `REDIS_ADDR` | Redis for routing cache and rate limiting |
| Webhook secrets | For outbound webhooks to ordering-backend |

---

## References

- [shared-docs/CROSS-SERVICE-DATA-OWNERSHIP.md](../../../shared-docs/CROSS-SERVICE-DATA-OWNERSHIP.md) — Canonical data ownership; logistics owns tasks, riders, fleets, PoD; ordering-backend stores only references.
- [Ordering-backend integrations](../../../ordering-service/ordering-backend/docs/integrations.md) — Logistics Service section documents REST, events, webhooks, and data ownership from ordering’s perspective.
- [Logistics API plan](../plan.md) — §2.5 Integration Points by Service.
- [Logistics API architecture](architecture.md) — Event architecture, RBAC, location tracking.
