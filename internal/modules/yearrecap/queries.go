package yearrecap

import (
	"context"
	"database/sql"
	"strconv"
	"time"

	"github.com/google/uuid"
)

// The recap's SQL. Business figures read delivery tasks over the (tenant_id, created_at)
// index; a rider's read their own assignments. Delivered means status delivered or completed,
// on time means proof of delivery captured by the SLA due time, the same rules as the
// analytics endpoints. Nothing loads tasks into memory.

const delivered = `t.status IN ('delivered', 'completed')`

// creditedTo joins the assignment that kept the job (not declined or taken back).
const creditedTo = `JOIN task_assignments a ON a.task_id = t.id AND a.status NOT IN ('declined', 'unassigned')`

type figures struct {
	Delivered      int
	DistanceKm     float64
	SLACount       int
	OnTime         int
	AvgMinutes     float64
	Riders         int
	TopZone        string
	TopZoneCount   int
	BestMonth      time.Month
	MonthCount     int
	BusiestWeekday time.Weekday
	WeekdayCount   int
	BusiestHour    int
	HourCount      int
	Rating         float64
	Ratings        int
}

// Store runs the recap's SQL.
type Store struct{ db *sql.DB }

// NewStore wraps the service's database handle.
func NewStore(db *sql.DB) *Store { return &Store{db: db} }

// scope narrows the queries to one rider's credited jobs when rider is set.
func scope(rider uuid.UUID, args []any) (join, where string, out []any) {
	if rider == uuid.Nil {
		return "", "", args
	}
	args = append(args, rider)
	return " " + creditedTo, " AND a.fleet_member_id = $" + strconv.Itoa(len(args)), args
}

func (s *Store) figures(ctx context.Context, tenantID, rider uuid.UUID, from, to time.Time, tz string) (figures, error) {
	var f figures
	join, where, args := scope(rider, []any{tenantID, from, to})
	base := `FROM tasks t` + join + `
LEFT JOIN proof_of_deliveries p ON p.task_id = t.id
WHERE t.tenant_id = $1 AND t.created_at >= $2 AND t.created_at < $3 AND t.task_type = 'delivery'` + where
	var avg sql.NullFloat64
	err := s.db.QueryRowContext(ctx, `
SELECT count(*) FILTER (WHERE `+delivered+`),
       COALESCE(sum((t.metadata->>'distance_km')::numeric) FILTER (WHERE `+delivered+` AND (t.metadata->>'distance_km') ~ '^[0-9.]+$'), 0),
       count(*) FILTER (WHERE t.sla_due_at IS NOT NULL AND p.captured_at IS NOT NULL),
       count(*) FILTER (WHERE t.sla_due_at IS NOT NULL AND p.captured_at <= t.sla_due_at),
       avg(EXTRACT(EPOCH FROM (p.captured_at - t.created_at)) / 60)
         FILTER (WHERE p.captured_at - t.created_at BETWEEN interval '0' AND interval '24 hours')
`+base, args...).Scan(&f.Delivered, &f.DistanceKm, &f.SLACount, &f.OnTime, &avg)
	if err != nil || f.Delivered == 0 {
		return f, err
	}
	f.AvgMinutes = avg.Float64

	// Peaks of delivered jobs in the tenant's timezone, in one pass.
	pargs := append(append([]any{}, args...), tz)
	tzArg := "$" + strconv.Itoa(len(pargs))
	rows, err := s.db.QueryContext(ctx, `
SELECT m, d, h, count(*)
FROM (SELECT extract(month FROM t.created_at AT TIME ZONE `+tzArg+`)::int AS m,
             extract(dow FROM t.created_at AT TIME ZONE `+tzArg+`)::int AS d,
             extract(hour FROM t.created_at AT TIME ZONE `+tzArg+`)::int AS h
      FROM tasks t`+join+`
      WHERE t.tenant_id = $1 AND t.created_at >= $2 AND t.created_at < $3 AND t.task_type = 'delivery' AND `+delivered+where+`) x
GROUP BY GROUPING SETS ((m), (d), (h))`, pargs...)
	if err != nil {
		return f, err
	}
	defer rows.Close()
	for rows.Next() {
		var m, d, h sql.NullInt64
		var n int
		if err := rows.Scan(&m, &d, &h, &n); err != nil {
			return f, err
		}
		switch {
		case m.Valid && n > f.MonthCount:
			f.BestMonth, f.MonthCount = time.Month(m.Int64), n
		case d.Valid && n > f.WeekdayCount:
			f.BusiestWeekday, f.WeekdayCount = time.Weekday(d.Int64), n
		case h.Valid && n > f.HourCount:
			f.BusiestHour, f.HourCount = int(h.Int64), n
		}
	}
	if err := rows.Err(); err != nil {
		return f, err
	}

	if rider != uuid.Nil {
		var rating sql.NullFloat64
		err = s.db.QueryRowContext(ctx, `
SELECT avg(rating), count(*) FROM rider_ratings
WHERE tenant_id = $1 AND fleet_member_id = $4 AND created_at >= $2 AND created_at < $3`, args...).Scan(&rating, &f.Ratings)
		f.Rating = rating.Float64
		return f, err
	}

	err = s.db.QueryRowContext(ctx, `
SELECT count(DISTINCT a.fleet_member_id)
FROM tasks t `+creditedTo+`
WHERE t.tenant_id = $1 AND t.created_at >= $2 AND t.created_at < $3 AND t.task_type = 'delivery' AND `+delivered, args...).Scan(&f.Riders)
	if err != nil {
		return f, err
	}
	err = s.db.QueryRowContext(ctx, `
SELECT t.metadata->>'zone_name', count(*)
FROM tasks t
WHERE t.tenant_id = $1 AND t.created_at >= $2 AND t.created_at < $3 AND t.task_type = 'delivery' AND `+delivered+`
  AND COALESCE(t.metadata->>'zone_name', '') <> ''
GROUP BY 1
ORDER BY 2 DESC, 1
LIMIT 1`, args...).Scan(&f.TopZone, &f.TopZoneCount)
	if err == sql.ErrNoRows {
		err = nil
	}
	return f, err
}

// deliveredBetween counts delivered jobs over a span, for the growth card.
func (s *Store) deliveredBetween(ctx context.Context, tenantID uuid.UUID, from, to time.Time) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
SELECT count(*) FROM tasks t
WHERE t.tenant_id = $1 AND t.created_at >= $2 AND t.created_at < $3 AND t.task_type = 'delivery' AND `+delivered,
		tenantID, from, to).Scan(&n)
	return n, err
}
