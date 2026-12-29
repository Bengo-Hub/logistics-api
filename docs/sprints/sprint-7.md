# Sprint 7 – Billing, Expenses & Subscription (Weeks 14-15)

**Status**: Not Started  
**Start Date**: TBD  
**Target Completion**: TBD

## Goals

- Implement usage metrics (tasks, km) with plan gating for advanced features.
- Build tariff system (base fare, per-km, per-minute, surcharges) with payout calculations.
- Create expense export to treasury (fuel/toll/parking/maintenance) with GL mapping and cost centers.
- Add receipts upload and mileage reimbursement support.

## Detailed Tasks

### 8.1 Usage Metrics & Plan Gating
- [ ] Usage tracking:
  - `usage_metrics` table: `tenant_id`, `metric_type` (tasks/km/api_calls), `period_start`, `period_end`, `value`, `limit` (from subscription)
  - Background job: aggregate daily/weekly/monthly usage
- [ ] Subscription integration:
  - Query treasury/auth-service for plan entitlements: `GET /v1/{tenant}/subscription`
  - Extract: `max_tasks_per_month`, `max_km_per_month`, `features[]` (advanced_routing, marketplace, analytics)
- [x] Feature gating (status 2026-10-10): `RequireFeature` reads `subscription_features` from the token for `rider_management` (fleet writes), `live_tracking` (fleet map and WebSocket) and `route_optimisation` (matrix). Plan limits `routing_requests_per_month` and `live_tracking_requests_per_month` count per calendar month (shared-ratelimit v0.3.0 `NewMonthlyQuota`); the old `*_per_day` keys never matched the catalog, so caps were off until `b8daf3f`.
  - Tiers (subscriptions-api `e1505d0`): tier 1 rider management, assignment, dispatch, delivery areas; tier 2 adds driver analytics and performance reports; tier 3 adds live tracking, route optimisation, API access. Prod re-seed pending approval.
  - Open: logistics-ui pages still need the treasury-style `SubscriptionGate` on every gated page and badges on all gated sidebar items.
- [ ] Usage API:
  - `GET /v1/{tenant}/usage/metrics` → current usage vs limits
  - `GET /v1/{tenant}/usage/overage` → overage charges (if applicable)

### 8.1b Access control (status 2026-10-10)
- [x] System roles (admin, dispatcher, driver) defined once (`rbac.SystemRoles`), ensured for every tenant by the startup seed and on demand; one permission rule (`rbac.Service.HasPermission`) with tenant admin bypass and SSO role mapping; driver role limited to own work; fleet and notification reads gated; Roles page API with usable views (`e366fbe`, `ef7c7b7`).
- [x] Integration intake gated on an active fleet (one check in the tasks service, 409 no_active_fleet to S2S callers) and modules mapped for every auth-api use case (`0a4ae1b`).
- [x] One subscription gate (`06aeb3a`): tenants whose plan has no logistics are never provisioned (JIT 403, user events skipped, tenant events not mirrored) and their tasks are refused (409 logistics_not_in_plan). kura (axle load enforcement) removed from logistics with backups.
- [x] Shifts scoped to the tenant and permission-gated (see sprint 3); ordering lists assignable riders over S2S (`GET /s2s/dispatch/{tenant}/riders`, slim view with no KYC) so its staff need no logistics fleet permission. Tasks list takes `rider_id` for a rider's job history.
- [x] Earnings access (2026-10-13): statements and billing events need `logistics.earnings.view`; generating and settling statements (settling sends a real payout through treasury) and reading or changing another rider's payout details need `logistics.earnings.manage` (tenant admins, or granted). Before this any signed-in user of the business, riders included, could settle statements and change any rider's payout phone. Settling claims the statement (draft to processing in one conditional update) before calling treasury, so two clicks cannot pay twice, and releases it if treasury fails. Riders set their own payout details through `GET|PUT /riders/me/payout-method`; phones are normalised with the shared `httpware/contact` (v0.7.0).
- [x] Open rider applications (2026-10-13, user decision): a rider who signs up in the rider app without an invite applies with their first profile save (`fleet.Service.Apply`: pending freelance member, `metadata.source=self_signup`); the business approves on the Riders page. Members list takes several statuses (`pending,pending_review` = waiting for approval). Note: the stale-application job deletes `invited`, `pending` and `pending_review` members 7 days after creation, including riders who sent documents the business has not reviewed.
- [x] Internal rider onboarding (2026-10-17/18, plan `.claude/plans/logistics-internal-rider-onboarding-2026-10-17.md`): `POST /fleet/members/onboard` adds a staff rider directly, active at once, with pay basis (`employment.pay_basis` payroll or earning_rules, replacing `per_task_earnings`) and a vehicle (link a free one or register one). auth-api creates the SSO account (temporary password, change forced on first sign-in) and logistics emails it (`logistics/rider_account`, direct to notifications-api, not the outbox); the admin sees the password once. ID number required, uploads optional. Vehicles: one rule module, per-tenant plates (global index dropped in `cmd/migrate`), `GET /fleet/vehicles` with a SQL summary, tenant-checked link/unlink. Bugs fixed on the way: stub users never moved onto the auth id (the `auth.user.created` reconcile hit the `(tenant_id, email)` unique index and first sign-in linked the stub in place), so invited riders' role grants did not match their token; now `fleet.RekeyUser` everywhere. Profile save swallowed a failed vehicle create; assigning a vehicle had no tenant check; deleting a rider deleted company vehicles.
  - Open: verify in production that `vehicles_license_plate_key` is gone and onboard one rider end to end (email received, forced password change, rider app shows jobs). Riders invited before 2026-10-18 whose stub was linked in place are moved onto the auth id on their next sign-in (`EnsureUserFromToken`); to see who has not signed in since, `SELECT id, email FROM users WHERE auth_service_user_id IS NOT NULL AND id <> auth_service_user_id` (read-only).
- [x] Vehicle insurance enforcement (2026-10-18, plan `.claude/plans/logistics-internal-rider-onboarding-2026-10-17.md`, contract `docs/onboarding-flows.md` "Vehicle insurance"): one rule (`fleet.VehicleBlock` and its SQL twin `fleet.DispatchablePredicate`) keeps riders on an inactive, uninsured or expired-insurance vehicle off jobs in auto-dispatch, batch dispatch, manual assignment, self-claim and the S2S rider list. Per-tenant policy keys `logistics.block_expired_insurance`, `logistics.block_uninsured_vehicles` (both default block) and `logistics.insurance_reminder_days` (7), with `DELETE /settings/{key}` to return to the platform default. Hourly monitor sends one reminder and one expiry notice per policy and deactivates expired vehicles; renewal by admin or rider reactivates. One settings reader (`modules/settings`) and one local time zone (`shared/localtime`) replace the per-module copies. Migration `20261018104000_vehicle_insurance_expiry_index`.
  - Open: WhatsApp templates `logistics_insurance_*_v1_btn` need the template sync and Meta approval before they send (email works at once). Verify the monitor's first run in production logs.
- [x] Roles are platform-wide (2026-10-13, `feedback_shared_core_reference_data`): `logistics_roles` has no `tenant_id` and a unique `role_code`; assignments stay per tenant. `cmd/migrate` `globalizeRoles` merges the per-tenant copies once (backups `*_bk_global_20261013`). The role's `user_assignments` edge reused nothing (Ent had added a never-set FK column), so roles granted on the Roles page gave no permissions; it now reads `role_id`.
- [x] Tier 2 feature gates (2026-10-13): `auto_dispatch` (auto-assign on intake and redispatch through `tasks.Service.AutoAssignEnabled`, plus the nearest rider action), `rider_shifts` (the shift schedule; going online is not gated) and `rider_payouts` (statements, generate, settle, other riders' payout details). Codes in `internal/consts/features.go`; granted to tier 2 and 3 by the subscriptions seed (`15bdad1`, re-seeded in production).
- [x] Analytics (2026-10-13): periods are calendar days in `REPORTS_TIMEZONE` (default Africa/Nairobi; "today" used to start at 03:00 in Kenya) through one `analyticsPeriod` helper for KPIs, zones, series and riders. New `GET /analytics/series` (hourly today, daily otherwise, empty buckets filled) and `GET /analytics/riders` (per rider jobs, delivered, failed, delivery time, on time, rating; top 50), each one grouped SQL scan. KPI utilization is riders who worked over active riders (it was active over all riders). logistics-ui charts drew random numbers; they now use the series.
- [x] Rider inbox (2026-10-13): `logistics_notifications.recipient_member_id` (nullable, indexed with tenant and created_at; migration `20261013110000_add_notification_recipient`). NULL rows stay dispatcher alerts; set rows are one rider's messages (job assigned, moved by a dispatcher, cancelled, payout sent), listed and read at `/riders/me/notifications` and pushed live on `/riders/me/notifications/stream`. The hub fans rider messages out on a per-rider key, so neither audience sees the other's.
- [x] Housekeeping (2026-10-13): `task_sla_open` predicate written in the canonical form Postgres stores, so migration diffs stop proposing to drop and recreate it (no production DDL). The served OpenAPI spec (`internal/http/handlers/swagger.yaml`) lists the S2S rider list, analytics KPIs/series/riders, shifts, rider shift, rider inbox, payout method and settle routes, with the right production host; the unused duplicate `internal/http/docs` package was removed.
- [x] Tenant settings reduced to what code reads (`auto_assign_enabled`, `pod_required`, now enforced for riders); eight dead keys retired (`c311ffd`).

### 8.2 Tariffs & Payouts
- [x] Customer delivery tariffs, done 2026-10-10 without a separate table: area fees on zones plus the per-tenant `logistics.delivery_quote_policy` (per-km, minimum, rounding, geofence buffer); one quote rule for every service (`docs/delivery-zones.md`). Rider pay uses the order's delivery fee, else the rider pricing rules, else the same policy by real trip distance.
- [ ] Tariff profiles with per-minute and time-of-day surcharges (remaining scope; `tariff_profiles` table, see ERD):
  - `name`, `base_fare`, `per_km_rate`, `per_minute_rate`, `surcharge_json` (peak_time/overnight), `is_active`
- [ ] Fare calculation:
  - `CalculateFare(ctx, task, tariffProfile)` → uses `route_metrics.actual_distance_meters`, `actual_duration_seconds`
  - Apply surcharges: check `requested_pickup_at` for peak/overnight
  - Store in `tariff_applications` table
- [x] Staff (salaried) riders, done 2026-10-10: `fleet_members.metadata.employment` = `freelance` (paid per delivery) or `staff` (erp-api payroll, no per-task pay unless `per_task_earnings`). Per diem and allowances are erp-api expense claims: on completion logistics calls `POST /hrm/claims/external` with the trip facts and keeps `metadata.per_diem_claim` on the task; rates, job group rates, minimum distance, tax and approval live in erp-api's `hrm.per_diem_policy`. Endpoints: `PUT /fleet/members/{id}/employment`, `POST /tasks/{id}/per-diem`, `POST /riders/me/tasks/{id}/per-diem`. See `docs/integrations.md`.
  - Open: rider-app staff view (trips and claim status instead of earnings, claim with days); erp-ui per diem policy card.
- [ ] Payout calculation:
  - `earnings_statements` table: `fleet_member_id`, `period_start`, `period_end`, `gross_amount`, `net_amount` (after deductions), `bonus_amount`, `deduction_amount`
  - Background job: aggregate completed tasks per driver per period
  - Apply deductions: platform fee, penalties (SLA breaches, incidents)
- [ ] Payout export:
  - Emit `billing_events` to treasury: `event_type='payout'`, `amount`, `fleet_member_id`, `period`
  - Treasury processes payout via MPesa B2C or bank transfer

### 8.3 Expense Export to Treasury

Note 2026-10-10: staff rider per diem and allowances do not go through this path; they are erp-api claims (see 8.2). Fuel, toll and parking for staff drivers should follow the same erp-api claim route rather than a logistics expenses table.
- State 2026-12-29: this service's part of the next three items is live. They work for a business only once the matching treasury-api release (commit `de6bed5d`) and the Costs screen of logistics-ui are out; until then the cost routes answer with an error. Tick them then.
- [ ] Expense ingestion (plan `.claude/plans/vehicle-costs-and-van-outlets-2026-12-29.md`): `POST /fleet/vehicles/{id}/costs` books a paid cost straight in treasury. There is no `expenses` table here. A cost a driver paid from their own pocket stays an erp-api claim.
- [ ] GL mapping, built with it: logistics sends an expense category code (`FUEL`, `TOLLS_PARKING`, `VEHICLE_REPAIRS`, `VEHICLE_INSURANCE`, `VEHICLE_OTHER`) and treasury posts it to 6210 Motor Vehicle Running Costs. A tenant that wants another account makes its own category with the same code in treasury.
- [ ] Cost centre support, built with it: every vehicle of the business has its own cost centre in treasury, and a van that sells books its costs on its outlet.
- [ ] Receipt upload: a receipt is attached to the expense in treasury for now; a photo from the Vehicles page is still open.
- [ ] Mileage reimbursement:
  - `POST /v1/{tenant}/mileage-logs` → driver logs mileage (start/end odometer, route_id)
  - Calculate: `(end_odometer - start_odometer) * per_km_rate` (from policy)
  - Create expense automatically: `category='mileage_reimbursement'`
  - Export to treasury as expense

## Dependencies

- Sprint 2 complete (tasks exist for fare calculation)
- Sprint 3 complete (routes exist for distance/duration)
- Treasury service exposes expense/bill/journal APIs
- Auth-service exposes subscription entitlements

## Acceptance Criteria

- [ ] Usage metrics are tracked accurately
- [ ] Feature gating blocks unauthorized features
- [ ] Tariffs calculate fares correctly with surcharges
- [ ] Payouts are calculated and exported to treasury
- [ ] Expenses are ingested and exported with GL mapping
- [ ] Receipts are uploaded and linked to expenses
- [ ] Mileage logs create reimbursement expenses automatically

## Next Sprint Preview

Sprint 8 will add reverse logistics (returns/exchanges), PoD upgrades (photos/NFC), compliance (GDPR, data retention), and safety features (no-go zones, HAZMAT).

