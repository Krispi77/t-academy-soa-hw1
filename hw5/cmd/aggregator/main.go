package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"cinema/hw5/internal/retry"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

type metric struct {
	Date         string  `json:"date"`
	Metric       string  `json:"metric"`
	Value        float64 `json:"value"`
	CalculatedAt string  `json:"calculated_at"`
}
type summary struct {
	DAU       uint64  `json:"dau"`
	Started   uint64  `json:"started"`
	Finished  uint64  `json:"finished"`
	AvgWatch  float64 `json:"avg_watch"`
	Processed uint64  `json:"processed"`
}
type movie struct {
	MovieID string `json:"movie_id"`
	Views   uint64 `json:"views"`
}
type cohortSize struct {
	CohortDate string `json:"cohort_date"`
	CohortSize uint64 `json:"cohort_size"`
}
type cohortReturn struct {
	CohortDate string `json:"cohort_date"`
	Day        uint8  `json:"day"`
	Returned   uint64 `json:"returned"`
}
type cohortRow struct {
	CohortDate   string  `json:"cohort_date"`
	Day          uint8   `json:"day"`
	CohortSize   uint64  `json:"cohort_size"`
	Returned     uint64  `json:"returned"`
	RetentionPct float64 `json:"retention_pct"`
	CalculatedAt string  `json:"calculated_at"`
}
type movieRow struct {
	Date         string `json:"date"`
	MovieID      string `json:"movie_id"`
	Views        uint64 `json:"views"`
	Rank         uint32 `json:"rank"`
	CalculatedAt string `json:"calculated_at"`
}

type app struct {
	db    *sql.DB
	s3    *minio.Client
	chURL string
	mu    sync.Mutex
}

func (a *app) clickhouse(ctx context.Context, query string, rows any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.chURL, strings.NewReader(query))
	if err != nil {
		return err
	}
	res, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode != 200 {
		return fmt.Errorf("ClickHouse %s: %s", res.Status, strings.TrimSpace(string(data)))
	}
	if rows == nil {
		return nil
	}
	// JSONEachRow is newline-delimited; convert to a JSON array for typed decoding.
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(data) == 0 {
		return json.Unmarshal([]byte("[]"), rows)
	}
	return json.Unmarshal(append(append([]byte("["), bytes.Join(lines, []byte(","))...), ']'), rows)
}

func (a *app) insert(ctx context.Context, table string, rows any) error {
	value := reflectRows(rows)
	if len(value) == 0 {
		return nil
	}
	var body strings.Builder
	for _, row := range value {
		b, err := json.Marshal(row)
		if err != nil {
			return err
		}
		body.Write(b)
		body.WriteByte('\n')
	}
	return a.clickhouse(ctx, "INSERT INTO analytics."+table+" FORMAT JSONEachRow\n"+body.String(), nil)
}

// Small typed slices are converted to JSON messages for a shared insert path.
func reflectRows(rows any) []any {
	switch x := rows.(type) {
	case []metric:
		out := make([]any, len(x))
		for i, v := range x {
			out[i] = v
		}
		return out
	case []movieRow:
		out := make([]any, len(x))
		for i, v := range x {
			out[i] = v
		}
		return out
	case []cohortRow:
		out := make([]any, len(x))
		for i, v := range x {
			out[i] = v
		}
		return out
	}
	return nil
}

func day(raw string) (time.Time, error) { return time.Parse("2006-01-02", raw) }

func (a *app) calculate(ctx context.Context, target time.Time) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	start := time.Now()
	date := target.Format("2006-01-02")
	lower := target.AddDate(0, 0, -7).Format("2006-01-02")
	log.Printf("aggregation started date=%s", date)
	var stats []summary
	q := fmt.Sprintf(`SELECT uniqExact(user_id) AS dau, countIf(event_type='VIEW_STARTED') AS started, countIf(event_type='VIEW_FINISHED') AS finished, if(finished=0,0,avgIf(progress_seconds,event_type='VIEW_FINISHED')) AS avg_watch, count() AS processed FROM analytics.raw_events FINAL WHERE event_date = '%s' FORMAT JSONEachRow`, date)
	if err := a.clickhouse(ctx, q, &stats); err != nil {
		return 0, err
	}
	if len(stats) != 1 {
		return 0, errors.New("summary query returned no row")
	}
	s := stats[0]
	now := time.Now().UTC().Format("2006-01-02 15:04:05.000")
	conversion := 0.0
	if s.Started > 0 {
		conversion = 100 * float64(s.Finished) / float64(s.Started)
	}
	metrics := []metric{{date, "dau", float64(s.DAU), now}, {date, "avg_watch_seconds", s.AvgWatch, now}, {date, "view_conversion_pct", conversion, now}, {date, "view_started", float64(s.Started), now}, {date, "view_finished", float64(s.Finished), now}}
	var movies []movie
	q = fmt.Sprintf(`SELECT movie_id, countIf(event_type='VIEW_STARTED') AS views FROM analytics.raw_events FINAL WHERE event_date = '%s' GROUP BY movie_id HAVING views>0 ORDER BY views DESC, movie_id FORMAT JSONEachRow`, date)
	if err := a.clickhouse(ctx, q, &movies); err != nil {
		return 0, err
	}
	movieRows := make([]movieRow, 0, len(movies))
	for i, m := range movies {
		movieRows = append(movieRows, movieRow{date, m.MovieID, m.Views, uint32(i + 1), now})
		metrics = append(metrics, metric{date, "movie_views:" + m.MovieID, float64(m.Views), now})
	}
	var sizes []cohortSize
	q = fmt.Sprintf(`SELECT cohort_date, count() AS cohort_size FROM (SELECT user_id, min(event_date) AS cohort_date FROM analytics.raw_events FINAL WHERE event_type='VIEW_STARTED' GROUP BY user_id) WHERE cohort_date BETWEEN '%s' AND '%s' GROUP BY cohort_date FORMAT JSONEachRow`, lower, date)
	if err := a.clickhouse(ctx, q, &sizes); err != nil {
		return 0, err
	}
	var returns []cohortReturn
	q = fmt.Sprintf(`WITH first_views AS (SELECT user_id, min(event_date) AS cohort_date FROM analytics.raw_events FINAL WHERE event_type='VIEW_STARTED' GROUP BY user_id), active AS (SELECT DISTINCT user_id, event_date FROM analytics.raw_events FINAL WHERE event_type='VIEW_STARTED') SELECT first_views.cohort_date AS cohort_date, dateDiff('day', first_views.cohort_date, active.event_date) AS day, uniqExact(first_views.user_id) AS returned FROM first_views INNER JOIN active ON first_views.user_id=active.user_id WHERE first_views.cohort_date BETWEEN '%s' AND '%s' AND day BETWEEN 0 AND 7 AND active.event_date <= '%s' GROUP BY cohort_date, day FORMAT JSONEachRow`, lower, date, date)
	if err := a.clickhouse(ctx, q, &returns); err != nil {
		return 0, err
	}
	counts := make(map[string]map[uint8]uint64)
	for _, r := range returns {
		if counts[r.CohortDate] == nil {
			counts[r.CohortDate] = make(map[uint8]uint64)
		}
		counts[r.CohortDate][r.Day] = r.Returned
	}
	cohorts := make([]cohortRow, 0)
	retentionMetrics := make([]metric, 0)
	for _, size := range sizes {
		cohortDate, err := day(size.CohortDate)
		if err != nil {
			return 0, err
		}
		age := int(target.Sub(cohortDate).Hours() / 24)
		if age > 7 {
			age = 7
		}
		for i := 0; i <= age; i++ {
			ret := counts[size.CohortDate][uint8(i)]
			pct := 0.0
			if size.CohortSize > 0 {
				pct = 100 * float64(ret) / float64(size.CohortSize)
			}
			cohorts = append(cohorts, cohortRow{size.CohortDate, uint8(i), size.CohortSize, ret, pct, now})
			if i == 1 || i == 7 {
				retentionMetrics = append(retentionMetrics, metric{size.CohortDate, fmt.Sprintf("retention_d%d_pct", i), pct, now})
			}
		}
	}
	// Include retention metrics for the requested cohort even before the window matures.
	for _, n := range []int{1, 7} {
		found := false
		for _, m := range metrics {
			if m.Metric == fmt.Sprintf("retention_d%d_pct", n) {
				found = true
			}
		}
		if !found {
			metrics = append(metrics, metric{date, fmt.Sprintf("retention_d%d_pct", n), 0, now})
		}
	}
	metrics = append(metrics, retentionMetrics...)
	if err := a.insert(ctx, "daily_metrics", metrics); err != nil {
		return 0, err
	}
	if err := a.insert(ctx, "daily_top_movies", movieRows); err != nil {
		return 0, err
	}
	if err := a.insert(ctx, "cohort_retention", cohorts); err != nil {
		return 0, err
	}
	err := retry.Do(ctx, 5, func() error {
		tx, err := a.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err = tx.ExecContext(ctx, "DELETE FROM daily_metrics WHERE date=$1 AND metric LIKE 'movie_views:%'", date); err != nil {
			return err
		}
		for _, m := range metrics {
			_, err = tx.ExecContext(ctx, `INSERT INTO daily_metrics(date,metric,value,calculated_at) VALUES($1,$2,$3,$4) ON CONFLICT(date,metric) DO UPDATE SET value=EXCLUDED.value,calculated_at=EXCLUDED.calculated_at`, m.Date, m.Metric, m.Value, m.CalculatedAt)
			if err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	if err != nil {
		return 0, err
	}
	log.Printf("aggregation finished date=%s raw_records=%d metrics=%d cohorts=%d duration=%s", date, s.Processed, len(metrics), len(cohorts), time.Since(start))
	return int(s.Processed), nil
}

func (a *app) export(ctx context.Context, target time.Time) error {
	date := target.Format("2006-01-02")
	return retry.Do(ctx, 5, func() error {
		rows, err := a.db.QueryContext(ctx, "SELECT date::text,metric,value,calculated_at FROM daily_metrics WHERE date=$1 ORDER BY metric", date)
		if err != nil {
			return err
		}
		defer rows.Close()
		var buf bytes.Buffer
		writer := csv.NewWriter(&buf)
		if err := writer.Write([]string{"date", "metric", "value", "calculated_at"}); err != nil {
			return err
		}
		count := 0
		for rows.Next() {
			var d, m string
			var v float64
			var at time.Time
			if err := rows.Scan(&d, &m, &v, &at); err != nil {
				return err
			}
			if err := writer.Write([]string{d, m, strconv.FormatFloat(v, 'f', -1, 64), at.UTC().Format(time.RFC3339Nano)}); err != nil {
				return err
			}
			count++
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if count == 0 {
			return fmt.Errorf("no metrics for %s", date)
		}
		writer.Flush()
		if err := writer.Error(); err != nil {
			return err
		}
		key := "daily/" + date + "/aggregates.csv"
		_, err = a.s3.PutObject(ctx, "movie-analytics", key, bytes.NewReader(buf.Bytes()), int64(buf.Len()), minio.PutObjectOptions{ContentType: "text/csv"})
		if err == nil {
			log.Printf("exported s3://movie-analytics/%s rows=%d", key, count)
		}
		return err
	})
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		res, err := (&http.Client{Timeout: 2 * time.Second}).Get("http://localhost:8000/health")
		if err != nil || res.StatusCode != 200 {
			os.Exit(1)
		}
		res.Body.Close()
		return
	}
	db, err := sql.Open("pgx", os.Getenv("POSTGRES_DSN"))
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := retry.Do(ctx, 15, func() error { return db.PingContext(ctx) }); err != nil {
		log.Fatal(err)
	}
	s3, err := minio.New(os.Getenv("S3_ENDPOINT"), &minio.Options{Creds: credentials.NewStaticV4(os.Getenv("S3_ACCESS_KEY"), os.Getenv("S3_SECRET_KEY"), ""), Secure: false})
	if err != nil {
		log.Fatal(err)
	}
	if err := retry.Do(ctx, 15, func() error {
		exists, err := s3.BucketExists(ctx, "movie-analytics")
		if err != nil {
			return err
		}
		if exists {
			return nil
		}
		return s3.MakeBucket(ctx, "movie-analytics", minio.MakeBucketOptions{})
	}); err != nil {
		log.Fatal(err)
	}
	a := &app{db: db, s3: s3, chURL: os.Getenv("CLICKHOUSE_URL")}
	if err := retry.Do(ctx, 15, func() error { return a.clickhouse(ctx, "SELECT 1", nil) }); err != nil {
		log.Fatal(err)
	}
	interval, err := time.ParseDuration(os.Getenv("AGGREGATION_INTERVAL"))
	if err != nil || interval <= 0 {
		interval = 5 * time.Minute
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			today := time.Now().UTC()
			yesterday := today.AddDate(0, 0, -1)
			if _, err := a.calculate(ctx, yesterday); err != nil {
				log.Printf("scheduled aggregation failed: %v", err)
			}
			if _, err := a.calculate(ctx, today); err != nil {
				log.Printf("current-day aggregation failed: %v", err)
			}
			// D1 and D7 become final after the daily export. Refresh archived
			// cohort files when those windows mature or late events arrive.
			for age := 1; age <= 8; age++ {
				d := today.AddDate(0, 0, -age)
				var exists bool
				err := a.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM daily_metrics WHERE date=$1)", d.Format("2006-01-02")).Scan(&exists)
				if err != nil {
					log.Printf("scheduled export lookup failed date=%s: %v", d.Format("2006-01-02"), err)
					continue
				}
				if exists {
					if err := a.export(ctx, d); err != nil {
						log.Printf("scheduled export failed date=%s: %v", d.Format("2006-01-02"), err)
					}
				}
			}
			<-ticker.C
		}
	}()
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	dateParam := func(w http.ResponseWriter, r *http.Request) (time.Time, bool) {
		d, err := day(r.URL.Query().Get("date"))
		if err != nil {
			http.Error(w, "date must be YYYY-MM-DD", 400)
			return time.Time{}, false
		}
		return d, true
	}
	mux.HandleFunc("/recalculate", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", 405)
			return
		}
		d, ok := dateParam(w, r)
		if !ok {
			return
		}
		n, err := a.calculate(r.Context(), d)
		if err != nil {
			log.Printf("recalculation failed: %v", err)
			http.Error(w, err.Error(), 503)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"date":%q,"processed":%d}`+"\n", d.Format("2006-01-02"), n)
	})
	mux.HandleFunc("/export", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", 405)
			return
		}
		d, ok := dateParam(w, r)
		if !ok {
			return
		}
		if err := a.export(r.Context(), d); err != nil {
			log.Printf("export failed: %v", err)
			http.Error(w, err.Error(), 503)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"key":%q}`+"\n", "daily/"+d.Format("2006-01-02")+"/aggregates.csv")
	})
	log.Fatal(http.ListenAndServe(":8000", mux))
}
