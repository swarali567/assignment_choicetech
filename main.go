package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/gorilla/mux"
	"github.com/joho/godotenv"
	"github.com/redis/go-redis/v9"
	"github.com/xuri/excelize/v2"
)

type Employee struct {
	ID        uint64    `json:"id"`
	FirstName string    `json:"first_name"`
	LastName  string    `json:"last_name"`
	Company   string    `json:"company"`
	Address   string    `json:"address"`
	City      string    `json:"city"`
	Country   string    `json:"country"`
	Postal    string    `json:"postal"`
	Phone     string    `json:"phone"`
	Email     string    `json:"email"`
	Web       string    `json:"web"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// error response structure
type apiError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func sendJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func sendErr(w http.ResponseWriter, status int, msg string) {
	sendJSON(w, status, apiError{Code: status, Message: msg})
}

// middleware: recover from panics and log
func recoverMW() mux.MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if rec := recover(); rec != nil {
					log.Printf("panic: %v", rec)
					sendErr(w, http.StatusInternalServerError, "internal server error")
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// middleware: per-request timeout
func timeoutMW(d time.Duration) mux.MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), d)
			defer cancel()
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func getEnv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	_ = godotenv.Load()

	appPort := getEnv("APP_PORT", "8080")

	mysqlHost := getEnv("MYSQL_HOST", "db")
	mysqlPort := getEnv("MYSQL_PORT", "3306")
	mysqlDB := getEnv("MYSQL_DATABASE", "employees")
	mysqlUser := getEnv("MYSQL_USER", "excel_user")
	mysqlPass := getEnv("MYSQL_PASSWORD", "excel_pass")

	redisAddr := getEnv("REDIS_ADDR", "redis:6379")
	redisDB := getEnv("REDIS_DB", "0")
	redisPass := getEnv("REDIS_PASSWORD", "")

	// Initialize Redis client (will be used by the real app)
	redisDBIndex, _ := strconv.Atoi(redisDB)
	rdb := redis.NewClient(&redis.Options{Addr: redisAddr, Password: redisPass, DB: redisDBIndex})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		log.Printf("warning: redis not ready yet: %v", err)
	}

	// MySQL connection
	dsn := fmt.Sprintf("%s:%s@tcp(%s:%s)/%s?parseTime=true&charset=utf8mb4,utf8", mysqlUser, mysqlPass, mysqlHost, mysqlPort, mysqlDB)
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		log.Fatal(err)
	}
	if err := db.Ping(); err != nil {
		log.Printf("warning: mysql not ready: %v", err)
	}

	// HTTP routes
	router := mux.NewRouter()
	router.StrictSlash(true)
	// middleware: recover and request timeout
	router.Use(recoverMW())
	router.Use(timeoutMW(15 * time.Second))
	router.NotFoundHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("not found: %s %s", r.Method, r.URL.Path)
		sendErr(w, http.StatusNotFound, "route not found")
	})
	router.MethodNotAllowedHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("method not allowed: %s %s", r.Method, r.URL.Path)
		sendErr(w, http.StatusMethodNotAllowed, "method not allowed")
	})
	router.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}).Methods(http.MethodGet)

	// Import (serves as Create)
	router.HandleFunc("/employees/import", importEmployeesHandler(db, rdb)).Methods(http.MethodPost)

	// List (from Redis list cache, fallback to DB)
	router.HandleFunc("/employees", listEmployeesHandler(db, rdb)).Methods(http.MethodGet)

	// Job status
	router.HandleFunc("/jobs/{id}", jobStatusHandler(rdb)).Methods(http.MethodGet)

	// CRUD (no standalone create)
	router.HandleFunc("/employees/{id}", getEmployeeHandler(db, rdb)).Methods(http.MethodGet)
	router.HandleFunc("/employees/{id}", updateEmployeeHandler(db, rdb)).Methods(http.MethodPut)
	router.HandleFunc("/employees/{id}", deleteEmployeeHandler(db, rdb)).Methods(http.MethodDelete)

	// Log registered routes for debugging
	_ = router.Walk(func(route *mux.Route, router *mux.Router, ancestors []*mux.Route) error {
		tpl, _ := route.GetPathTemplate()
		mths, _ := route.GetMethods()
		if tpl == "" {
			tpl = "<custom>"
		}
		log.Printf("route: %s methods=%v", tpl, mths)
		return nil
	})

	log.Printf("listening on :%s", appPort)
	srv := &http.Server{Addr: ":" + appPort, Handler: router}
	log.Fatal(srv.ListenAndServe())
}

func importEmployeesHandler(db *sql.DB, rdb *redis.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(32 << 20); err != nil { // 32MB
			sendErr(w, http.StatusBadRequest, "invalid multipart form")
			return
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			sendErr(w, http.StatusBadRequest, "missing file field 'file'")
			return
		}
		defer file.Close()

		// basic validation: extension .xlsx and optional MIME check
		nameLower := strings.ToLower(header.Filename)
		if !strings.HasSuffix(nameLower, ".xlsx") {
			sendErr(w, http.StatusBadRequest, "only .xlsx files are supported")
			return
		}

		buf, err := readAllFile(file, header)
		if err != nil {
			sendErr(w, http.StatusBadRequest, err.Error())
			return
		}

		jobID := strconv.FormatInt(time.Now().UnixNano(), 10)
		_ = rdb.Set(r.Context(), "job:"+jobID, "processing", 30*time.Minute).Err()
		go func(job string, data []byte) {
			if err := processExcelAndStore(context.Background(), db, rdb, data); err != nil {
				_ = rdb.Set(context.Background(), "job:"+job, "error:"+err.Error(), 30*time.Minute).Err()
				return
			}
			_ = rdb.Set(context.Background(), "job:"+job, "done", 30*time.Minute).Err()
			// invalidate list cache after successful import
			cacheDeleteEmployeeList(rdb)
		}(jobID, buf)

		sendJSON(w, http.StatusAccepted, map[string]string{"job_id": jobID, "status": "accepted"})
	}
}

func readAllFile(file multipart.File, header *multipart.FileHeader) ([]byte, error) {
	// Limit read to reasonable size to prevent memory issues (e.g., 50MB)
	const maxSize = 50 << 20
	if header.Size > maxSize {
		return nil, errors.New("file too large")
	}
	b, err := io.ReadAll(io.LimitReader(file, maxSize))
	if err != nil {
		return nil, err
	}
	return b, nil
}

func processExcelAndStore(ctx context.Context, db *sql.DB, rdb *redis.Client, data []byte) error {
	f, err := excelize.OpenReader(bytesReader(data))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	sheets := f.GetSheetList()
	if len(sheets) == 0 {
		return errors.New("no sheets in excel")
	}
	sheet := sheets[0]

	rows, err := f.Rows(sheet)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	// Validate headers
	if !rows.Next() {
		return errors.New("empty sheet")
	}
	headerRow, err := rows.Columns()
	if err != nil {
		return err
	}
	if err := validateHeaders(headerRow); err != nil {
		return err
	}

	// enforce a DB timeout for the import work
	if deadline, ok := ctx.Deadline(); ok {
		_ = deadline // retained for potential logging; noop here
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	// accumulate and bulk-insert in batches for performance
	const batchSize = 500
	var batch []Employee
	for rows.Next() {
		cols, err := rows.Columns()
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		e := employeeFromColumns(cols)
		// basic per-row validation (trim overly long fields)
		e.Email = strings.TrimSpace(e.Email)
		if e.Email == "" {
			// skip rows without email
			continue
		}
		batch = append(batch, e)
		if len(batch) >= batchSize {
			if err := bulkInsertEmployees(ctx, tx, rdb, batch); err != nil {
				_ = tx.Rollback()
				return err
			}
			batch = batch[:0]
		}
	}
	if len(batch) > 0 {
		if err := bulkInsertEmployees(ctx, tx, rdb, batch); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if err := rows.Error(); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return nil
}

func bulkInsertEmployees(ctx context.Context, tx *sql.Tx, rdb *redis.Client, items []Employee) error {
	if len(items) == 0 {
		return nil
	}
	// construct multi-values insert
	var (
		placeholders []string
		args         []interface{}
	)
	for _, e := range items {
		placeholders = append(placeholders, "(?,?,?,?,?,?,?,?,?,?)")
		args = append(args, e.FirstName, e.LastName, e.Company, e.Address, e.City, e.Country, e.Postal, e.Phone, e.Email, e.Web)
	}
	q := "INSERT INTO employee_details (first_name,last_name,company,address,city,country,postal,phone,email,web) VALUES " + strings.Join(placeholders, ",")
	res, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	// best-effort cache prime of last insert id range when possible
	if id, err := res.LastInsertId(); err == nil {
		lastID := uint64(id)
		// we don't know exact mapping for all rows; skip per-row cache here
		_ = lastID
	}
	return nil
}

func validateHeaders(headers []string) error {
	expected := []string{"first_name", "last_name", "company", "address", "city", "country", "postal", "phone", "email", "web"}
	if len(headers) < len(expected) {
		return errors.New("invalid columns: too few")
	}
	for i, exp := range expected {
		if i >= len(headers) {
			return fmt.Errorf("missing header %s", exp)
		}
		if normalizeHeader(toLower(headers[i])) != exp {
			return fmt.Errorf("invalid header at col %d: got %s want %s", i+1, headers[i], exp)
		}
	}
	return nil
}

func employeeFromColumns(cols []string) Employee {
	// Coerce all to strings; handle index bounds
	val := func(i int) string {
		if i < len(cols) {
			return cols[i]
		} else {
			return ""
		}
	}
	return Employee{
		FirstName: val(0),
		LastName:  val(1),
		Company:   val(2),
		Address:   val(3),
		City:      val(4),
		Country:   val(5),
		Postal:    val(6),
		Phone:     val(7),
		Email:     val(8),
		Web:       val(9),
	}
}

// helpers
func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }
func toLower(s string) string        { return strings.ToLower(strings.TrimSpace(s)) }
func normalizeHeader(s string) string {
	switch s {
	case "company_name":
		return "company"
	case "county":
		return "country"
	default:
		return s
	}
}

func getEmployeeHandler(db *sql.DB, rdb *redis.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		idStr := mux.Vars(r)["id"]
		id, err := strconv.ParseUint(idStr, 10, 64)
		if err != nil {
			sendErr(w, http.StatusBadRequest, "invalid id")
			return
		}

		// try cache
		if emp, ok := cacheGetEmployee(rdb, id); ok {
			sendJSON(w, http.StatusOK, emp)
			return
		}

		var e Employee
		row := db.QueryRow(`SELECT id,first_name,last_name,company,address,city,country,postal,phone,email,web,created_at,updated_at FROM employee_details WHERE id=?`, id)
		if err := row.Scan(&e.ID, &e.FirstName, &e.LastName, &e.Company, &e.Address, &e.City, &e.Country, &e.Postal, &e.Phone, &e.Email, &e.Web, &e.CreatedAt, &e.UpdatedAt); err != nil {
			if err == sql.ErrNoRows {
				sendErr(w, http.StatusBadRequest, "id does not exist")
				return
			}
			sendErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		cacheSetEmployee(rdb, e)
		sendJSON(w, http.StatusOK, e)
	}
}

func updateEmployeeHandler(db *sql.DB, rdb *redis.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		idStr := mux.Vars(r)["id"]
		id, err := strconv.ParseUint(idStr, 10, 64)
		if err != nil {
			sendErr(w, http.StatusBadRequest, "invalid id")
			return
		}
		var e Employee
		if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
			sendErr(w, http.StatusBadRequest, err.Error())
			return
		}
		e.ID = id
		res, err := db.Exec(`UPDATE employee_details SET first_name=?, last_name=?, company=?, address=?, city=?, country=?, postal=?, phone=?, email=?, web=? WHERE id=?`,
			e.FirstName, e.LastName, e.Company, e.Address, e.City, e.Country, e.Postal, e.Phone, e.Email, e.Web, id,
		)
		if err != nil {
			sendErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if rows, _ := res.RowsAffected(); rows == 0 {
			sendErr(w, http.StatusBadRequest, "id does not exist")
			return
		}
		// refresh cache
		cacheSetEmployee(rdb, e)
		// invalidate list cache
		cacheDeleteEmployeeList(rdb)
		sendJSON(w, http.StatusOK, e)
	}
}

func deleteEmployeeHandler(db *sql.DB, rdb *redis.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		idStr := mux.Vars(r)["id"]
		id, err := strconv.ParseUint(idStr, 10, 64)
		if err != nil {
			sendErr(w, http.StatusBadRequest, "invalid id")
			return
		}
		res, err := db.Exec(`DELETE FROM employee_details WHERE id=?`, id)
		if err != nil {
			sendErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if rows, _ := res.RowsAffected(); rows == 0 {
			sendErr(w, http.StatusBadRequest, "id does not exist")
			return
		}
		cacheDeleteEmployee(rdb, id)
		cacheDeleteEmployeeList(rdb)
		w.WriteHeader(http.StatusNoContent)
	}
}

func cacheKeyEmployee(id uint64) string { return fmt.Sprintf("employee:%d", id) }
func cacheKeyEmployeeList() string      { return "employee:list" }

func cacheSetEmployee(rdb *redis.Client, e Employee) {
	b, _ := json.Marshal(e)
	_ = rdb.Set(context.Background(), cacheKeyEmployee(e.ID), string(b), 10*time.Minute).Err()
}

func cacheSetEmployeeTTL(rdb *redis.Client, e Employee, ttl time.Duration) {
	b, _ := json.Marshal(e)
	_ = rdb.Set(context.Background(), cacheKeyEmployee(e.ID), string(b), ttl).Err()
}

func cacheGetEmployee(rdb *redis.Client, id uint64) (Employee, bool) {
	var e Employee
	s, err := rdb.Get(context.Background(), cacheKeyEmployee(id)).Result()
	if err != nil {
		return e, false
	}
	if err := json.Unmarshal([]byte(s), &e); err != nil {
		return e, false
	}
	return e, true
}

func cacheDeleteEmployee(rdb *redis.Client, id uint64) {
	_ = rdb.Del(context.Background(), cacheKeyEmployee(id)).Err()
}

func cacheDeleteEmployeeList(rdb *redis.Client) {
	_ = rdb.Del(context.Background(), cacheKeyEmployeeList()).Err()
}

func listEmployeesHandler(db *sql.DB, rdb *redis.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		// Try Redis list cache first
		if s, err := rdb.Get(ctx, cacheKeyEmployeeList()).Result(); err == nil && s != "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(s))
			return
		}

		// Fallback to DB
		rows, err := db.QueryContext(ctx, `SELECT id,first_name,last_name,company,address,city,country,postal,phone,email,web,created_at,updated_at FROM employee_details ORDER BY id DESC LIMIT 100`)
		if err != nil {
			sendErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer rows.Close()
		var employees []Employee
		for rows.Next() {
			var e Employee
			if err := rows.Scan(&e.ID, &e.FirstName, &e.LastName, &e.Company, &e.Address, &e.City, &e.Country, &e.Postal, &e.Phone, &e.Email, &e.Web, &e.CreatedAt, &e.UpdatedAt); err != nil {
				sendErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			employees = append(employees, e)
		}
		if err := rows.Err(); err != nil {
			sendErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		// Cache the list with a TTL and weak consistency
		if b, err := json.Marshal(employees); err == nil {
			_ = rdb.Set(ctx, cacheKeyEmployeeList(), string(b), 2*time.Minute).Err()
		}
		sendJSON(w, http.StatusOK, employees)
	}
}

func jobStatusHandler(rdb *redis.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := mux.Vars(r)["id"]
		if id == "" {
			sendErr(w, http.StatusBadRequest, "missing id")
			return
		}
		s, err := rdb.Get(r.Context(), "job:"+id).Result()
		if err != nil {
			sendErr(w, http.StatusBadRequest, "job id does not exist")
			return
		}
		sendJSON(w, http.StatusOK, map[string]string{"job_id": id, "status": s})
	}
}
