package main

import (
	"database/sql"
	"html/template"
	"log"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/joho/godotenv"
	_ "github.com/lib/pq"
	"golang.org/x/time/rate"
)

var (
	limiterMu sync.Mutex
	limiters  = make(map[string]*rate.Limiter)
)

func getVisitor(ip string) *rate.Limiter {
	limiterMu.Lock()
	defer limiterMu.Unlock()

	limiter, exists := limiters[ip]
	if !exists {
		// Limit: 3 requests per second, burst of 5 requests
		limiter = rate.NewLimiter(3, 5)
		limiters[ip] = limiter
	}
	return limiter
}

func rateLimitMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ip, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			ip = r.RemoteAddr
		}

		// Mendukung proxy seperti Cloudflare/Nginx
		forwarded := r.Header.Get("X-Forwarded-For")
		if forwarded != "" {
			ips := strings.Split(forwarded, ",")
			ip = strings.TrimSpace(ips[0])
		}

		limiter := getVisitor(ip)
		if !limiter.Allow() {
			http.Error(w, "429 Too Many Requests - Request ditolak karena terlalu sering. Mohon tunggu sebentar.", http.StatusTooManyRequests)
			return
		}

		next(w, r)
	}
}

type PageData struct {
	Quote    string
	Note     string
	Title    string
	Author   string
	Location string
}

// formatCFI mencoba mengekstrak info halaman atau bab dari epubcfi
func formatCFI(cfi string) string {
	// Coba cari halaman dari metadata Calibre (calibre_pb_84)
	reCalibre := regexp.MustCompile(`calibre_pb_(\d+)`)
	if match := reCalibre.FindStringSubmatch(cfi); len(match) > 1 {
		return match[1]
	}

	// Coba cari format halaman standar (page12 atau page_12)
	rePage := regexp.MustCompile(`(?i)page_?(\d+)`)
	if match := rePage.FindStringSubmatch(cfi); len(match) > 1 {
		return match[1]
	}

	// Jika tidak ada halaman fisik, ambil estimasi urutan bab/spine
	reChapter := regexp.MustCompile(`epubcfi\(/6/(\d+)`)
	if match := reChapter.FindStringSubmatch(cfi); len(match) > 1 {
		num, _ := strconv.Atoi(match[1])
		// Angka spine di epubcfi biasanya genap dan dikali 2
		chapter := num / 2
		if chapter > 0 {
			return strconv.Itoa(chapter)
		}
	}

	return ""
}

func main() {
	// Load .env dari folder induk
	err := godotenv.Load("../.env")
	if err != nil {
		log.Println("Warning: Could not load ../.env file")
	}

	postgresDSN := os.Getenv("POSTGRES_DSN")
	if postgresDSN == "" {
		log.Fatal("POSTGRES_DSN must be set di ../.env")
	}

	db, err := sql.Open("postgres", postgresDSN)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	tmpl := template.Must(template.ParseFiles("templates/index.html"))

	http.HandleFunc("/", rateLimitMiddleware(func(w http.ResponseWriter, r *http.Request) {
		noteID := r.URL.Path[1:] // Hapus '/' di awal untuk dapat UUID
		
		if noteID == "" || noteID == "favicon.ico" {
			http.NotFound(w, r)
			return
		}

		var pd PageData
		var note, epubCFI sql.NullString

		// Ambil data berdasarkan note_id
		query := `
			SELECT m.quote, m.note, b.title, b.author, m.epub_cfi 
			FROM master m
			JOIN books b ON m.book_id = b.id
			WHERE m.note_id = $1 AND m.deleted_at IS NULL
		`

		err := db.QueryRow(query, noteID).Scan(&pd.Quote, &note, &pd.Title, &pd.Author, &epubCFI)
		if err != nil {
			if err == sql.ErrNoRows {
				http.NotFound(w, r)
				return
			}
			http.Error(w, "Terjadi kesalahan database", http.StatusInternalServerError)
			return
		}

		if note.Valid { pd.Note = note.String }
		if epubCFI.Valid {
			pd.Location = formatCFI(epubCFI.String)
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		tmpl.Execute(w, pd)
	}))

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080" // Default port 8080
	}

	log.Printf("🚀 Web service berjalan di http://localhost:%s\n", port)
	log.Fatal(http.ListenAndServe(":"+port, nil))
}
