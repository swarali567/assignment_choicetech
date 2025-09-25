## Excel → MySQL (+ Redis cache) – Go service

Small Go HTTP service where we upload an Excel (.xlsx), it ingests rows into MySQL, and uses Redis for simple caching.

### What I built (quick overview)
- Import endpoint to upload an `.xlsx` and queue the work by a job id
- Parse the first sheet, validate headers, insert rows in batches to MySQL
- Redis cache for:
  - Single employee read-through cache
  - Employees list cache with short TTL
- Simple CRUD for `employee_details`
- Health check and basic middlewares (panic recovery + per-request timeout)

### Tech & libraries I used
- Go 1.23
- HTTP router: `github.com/gorilla/mux`
- MySQL driver: `github.com/go-sql-driver/mysql`
- Redis client: `github.com/redis/go-redis/v9`
- Excel reader: `github.com/xuri/excelize/v2`
- Env loader (optional): `github.com/joho/godotenv`
- Docker + docker-compose for local infra (MySQL 8, Redis 7)

### Data model (MySQL)
Table: `employee_details` with columns:
`id, first_name, last_name, company, address, city, country, postal, phone, email, web, created_at, updated_at`

Init SQL lives at `db/init/01_employees.sql` and docker-compose mounts it, so DB bootstraps automatically.

### Expected Excel headers
First row must contain (left to right):
`first_name, last_name, company, address, city, country, postal, phone, email, web`

Small relaxations handled:
- `company_name` → treated as `company`
- `county` → treated as `country`

Max upload size allowed ~50 MB, and only `.xlsx` is accepted.

---

### How to run (Docker – recommended)
Requirements: Docker Desktop

Commands:
```bash
docker compose up -d --build
# app on http://localhost:8080
```

This brings up 3 containers: Go app, MySQL, Redis. MySQL/Redis have healthchecks, app waits for them.

Environment (already in compose):
- `APP_PORT=8080`
- `MYSQL_HOST=db`, `MYSQL_PORT=3306`, `MYSQL_DATABASE=employees`, `MYSQL_USER=excel_user`, `MYSQL_PASSWORD=excel_pass`
- `REDIS_ADDR=redis:6379`, `REDIS_DB=0`, `REDIS_PASSWORD=` (empty)

Logs:
```bash
docker compose logs -f app | cat
```

Stop:
```bash
docker compose down -v
```

### How to run locally (without Docker)
You’ll need a running MySQL and Redis.

1) Start MySQL and create DB using `db/init/01_employees.sql`.
2) Start Redis on default port 6379.
3) Export envs or create a `.env` like:
```env
APP_PORT=8080
MYSQL_HOST=127.0.0.1
MYSQL_PORT=3306
MYSQL_DATABASE=employees
MYSQL_USER=excel_user
MYSQL_PASSWORD=excel_pass
REDIS_ADDR=127.0.0.1:6379
REDIS_DB=0
REDIS_PASSWORD=
```
4) Run the app:
```bash
go mod download
go run ./...
```

---

### Base URL
`http://localhost:8080`

### Health
- GET `/healthz` → `200 OK` with `ok`

### Import Excel (Create via file)
- POST `/employees/import`
- Content-Type: `multipart/form-data`
- Form key: `file` with your `.xlsx`
- Response: `{ "job_id": "...", "status": "accepted" }`
- Then poll job status with `/jobs/{job_id}`

Postman steps:
1) New request → POST → `http://localhost:8080/employees/import`
2) Body → form-data → key `file` (type File) → pick your `.xlsx`
3) Send → you’ll get `job_id`
4) Create GET `http://localhost:8080/jobs/<job_id>` and poll till status becomes `done`

Curl example:
```bash
curl -X POST http://localhost:8080/employees/import \
  -F "file=@./sample.xlsx"
```

### Job status
- GET `/jobs/{id}` → returns `{ job_id, status }` where status is `processing`, `done`, or `error:<msg>`

### List employees
- GET `/employees` → returns latest 100 rows (cached for 2 minutes)

### Get employee by id
- GET `/employees/{id}` → cached per id (10 minutes)

### Update employee
- PUT `/employees/{id}`
- Body (JSON):
```json
{
  "first_name": "Asha",
  "last_name": "Verma",
  "company": "Acme",
  "address": "Street 1",
  "city": "Pune",
  "country": "India",
  "postal": "411001",
  "phone": "+91-9999999999",
  "email": "asha.verma@example.com",
  "web": "https://example.com"
}
```

### Delete employee
- DELETE `/employees/{id}` → `204 No Content`

---

### Notes from my side (things I kept in mind)
- Added recover middleware so app doesn’t crash on panic
- Per-request timeout of 15s to avoid hanging requests
- Insert in batches (500 rows) to keep imports fast
- Cache invalidation on updates/deletes and post-import
- Kept responses consistent JSON and simple error shape `{code,message}`

### Troubleshooting
- Import says only `.xlsx` allowed → please re-save as `.xlsx`
- Headers mismatch → make sure the first row matches required headers
- MySQL not ready → wait a bit after compose up; there’s a healthcheck
- Redis not ready warning → app will log once and continue, should recover

That’s it. If you feel something is off or you want a CSV variant next, I can add it quickly.


