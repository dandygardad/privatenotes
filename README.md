# privatenotes

A set of automated workers and a beautiful web interface to sync Apple Books highlights directly to a local Postgres database, and automatically share them on X (Twitter). When users click the link on X, they are redirected to a stunning glassmorphism webpage displaying the highlight.

## Features
- **Sync Worker:** Automatically reads Apple Books' internal SQLite database and mirrors new highlights, notes, and book information to a PostgreSQL database.
- **Twitter Worker:** Detects new highlights in PostgreSQL and posts them to X (Twitter).
- **Auto-Update & Delete:** Editing or deleting highlights in Apple Books will automatically update or delete the respective tweet on X.
- **Web Interface:** A blazing fast, dark-mode glassmorphism UI written in Go (`html/template`) with built-in IP rate-limiting, and geolocation tracking.

## Configuration
Make sure to create a `.env` file in the root directory:
```env
# Database Configuration
POSTGRES_USER=youruser
POSTGRES_PASSWORD=yourpass
POSTGRES_HOST=127.0.0.1
POSTGRES_PORT=5432
POSTGRES_DB=ibooks

# Twitter / X API Credentials
X_API_KEY=...
X_API_SECRET=...
X_ACCESS_TOKEN=...
X_ACCESS_TOKEN_SECRET=...

# Web Service Port
PORT=8080
```

## Running the Project
**1. Run the Background Workers**
This will start both the SQLite-to-Postgres Sync Worker and the Twitter Bot Worker in parallel.
```bash
go run main.go
```

**2. Run the Web Server**
This will start the web UI that handles the `/note_id` links.
```bash
cd web
go run main.go
```
