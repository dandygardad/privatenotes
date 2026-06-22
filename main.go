package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/joho/godotenv"
	"github.com/lib/pq"
	_ "github.com/mattn/go-sqlite3"

	"github.com/michimani/gotwi"
	"github.com/michimani/gotwi/tweet/managetweet"
	"github.com/michimani/gotwi/tweet/managetweet/types"
)

type Highlight struct {
	UUID         string
	Title        string
	Author       string
	Quote        string
	Note         string
	EpubCFI      string
	CreationDate time.Time
}

func main() {
	err := godotenv.Load()
	if err != nil {
		log.Fatal("Error loading .env file")
	}

	annotationDir := os.Getenv("IBOOKS_ANNOTATION_DIR")
	libraryDir := os.Getenv("IBOOKS_LIBRARY_DIR")
	postgresDSN := os.Getenv("POSTGRES_DSN")
	syncIntervalStr := os.Getenv("SYNC_INTERVAL_MINUTES")

	// Setup gotwi env vars
	os.Setenv("GOTWI_API_KEY", os.Getenv("X_API_KEY"))
	os.Setenv("GOTWI_API_KEY_SECRET", os.Getenv("X_API_SECRET"))

	if annotationDir == "" || libraryDir == "" || postgresDSN == "" {
		log.Fatal("IBOOKS_ANNOTATION_DIR, IBOOKS_LIBRARY_DIR, and POSTGRES_DSN must be set in .env")
	}

	syncInterval, err := strconv.Atoi(syncIntervalStr)
	if err != nil || syncInterval <= 0 {
		syncInterval = 60
	}

	// Initialize Twitter Client
	var twitterClient *gotwi.Client
	if os.Getenv("X_ACCESS_TOKEN") != "" {
		in := &gotwi.NewClientInput{
			AuthenticationMethod: gotwi.AuthenMethodOAuth1UserContext,
			OAuthToken:           os.Getenv("X_ACCESS_TOKEN"),
			OAuthTokenSecret:     os.Getenv("X_ACCESS_TOKEN_SECRET"),
		}
		client, err := gotwi.NewClient(in)
		if err != nil {
			log.Printf("Gagal inisialisasi Twitter Client: %v\n", err)
		} else {
			twitterClient = client
			log.Println("Twitter Client berhasil disiapkan.")
		}
	}

	log.Println("Memulai Service iBooks to Postgres & Twitter...")

	// Jalankan sebagai goroutine yang terpisah agar tidak saling tunggu
	go startSyncWorker(syncInterval, annotationDir, libraryDir, postgresDSN)

	if twitterClient != nil {
		go startTwitterWorker(syncInterval, postgresDSN, twitterClient)
	} else {
		log.Println("Twitter Client tidak ada, worker Twitter dinonaktifkan.")
	}

	// Block main thread agar program tidak exit
	select {}
}

func findSQLiteFile(dir string, prefix string) (string, error) {
	pattern := filepath.Join(dir, prefix+"*.sqlite")
	files, err := filepath.Glob(pattern)
	if err != nil {
		return "", err
	}
	if len(files) == 0 {
		return "", fmt.Errorf("tidak menemukan file sqlite dengan awalan %s di %s", prefix, dir)
	}
	return files[0], nil
}

// WORKER 1: Khusus untuk sinkronisasi dari SQLite ke PostgreSQL
func startSyncWorker(interval int, annotationDir, libraryDir, postgresDSN string) {
	// Jalankan sekali saat start
	syncDatabase(annotationDir, libraryDir, postgresDSN)

	ticker := time.NewTicker(time.Duration(interval) * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			syncDatabase(annotationDir, libraryDir, postgresDSN)
		}
	}
}

func syncDatabase(annotationDir, libraryDir, postgresDSN string) {
	log.Println("[SYNC WORKER] Mencari file database Apple Books...")

	annotationDBPath, err := findSQLiteFile(annotationDir, "AEAnnotation")
	if err != nil {
		log.Printf("[SYNC WORKER] Error: %v\n", err)
		return
	}

	libraryDBPath, err := findSQLiteFile(libraryDir, "BKLibrary")
	if err != nil {
		log.Printf("[SYNC WORKER] Error: %v\n", err)
		return
	}

	sqliteDB, err := sql.Open("sqlite3", fmt.Sprintf("file:%s?mode=ro", annotationDBPath))
	if err != nil {
		log.Printf("[SYNC WORKER] Gagal membuka SQLite Annotation: %v", err)
		return
	}
	defer sqliteDB.Close()

	attachQuery := fmt.Sprintf("ATTACH DATABASE 'file:%s?mode=ro' AS lib;", libraryDBPath)
	_, err = sqliteDB.Exec(attachQuery)
	if err != nil {
		log.Printf("[SYNC WORKER] Gagal ATTACH database BKLibrary: %v", err)
		return
	}

	query := `
		SELECT
		  a.ZANNOTATIONUUID,
		  b.ZTITLE       AS book_title,
		  b.ZAUTHOR      AS author,
		  a.ZANNOTATIONSELECTEDTEXT AS quote,
		  a.ZANNOTATIONNOTE         AS note,
		  a.ZANNOTATIONLOCATION     AS epub_cfi,
		  datetime(a.ZANNOTATIONCREATIONDATE + 978307200, 'unixepoch') AS created_at
		FROM ZAEANNOTATION a
		JOIN lib.ZBKLIBRARYASSET b ON a.ZANNOTATIONASSETID = b.ZASSETID
		WHERE a.ZANNOTATIONDELETED = 0
		  AND a.ZANNOTATIONSELECTEDTEXT IS NOT NULL
		  AND a.ZANNOTATIONSELECTEDTEXT != ''
		ORDER BY b.ZTITLE, a.ZPLLOCATIONRANGESTART;
	`

	rows, err := sqliteDB.Query(query)
	if err != nil {
		log.Printf("[SYNC WORKER] Gagal query SQLite: %v", err)
		return
	}
	defer rows.Close()

	var highlights []Highlight
	for rows.Next() {
		var h Highlight
		var title, author, note, epubCfi sql.NullString
		var createdAt string

		err := rows.Scan(&h.UUID, &title, &author, &h.Quote, &note, &epubCfi, &createdAt)
		if err != nil {
			log.Printf("[SYNC WORKER] Error scan row: %v", err)
			continue
		}

		if title.Valid { h.Title = title.String }
		if author.Valid { h.Author = author.String }
		if note.Valid { h.Note = note.String }
		if epubCfi.Valid { h.EpubCFI = epubCfi.String }

		parsedTime, err := time.Parse("2006-01-02 15:04:05", createdAt)
		if err == nil {
			h.CreationDate = parsedTime
		} else {
			h.CreationDate = time.Now()
		}

		highlights = append(highlights, h)
	}

	if len(highlights) == 0 {
		log.Println("[SYNC WORKER] Tidak ada highlight ditemukan.")
		return
	}

	pgDB, err := sql.Open("postgres", postgresDSN)
	if err != nil {
		log.Printf("[SYNC WORKER] Gagal membuka PostgreSQL: %v", err)
		return
	}
	defer pgDB.Close()

	var activeUUIDs []string
	newCount := 0

	for _, h := range highlights {
		activeUUIDs = append(activeUUIDs, h.UUID)

		var bookID int64
		err = pgDB.QueryRow(`SELECT id FROM books WHERE title = $1 AND author = $2 LIMIT 1`, h.Title, h.Author).Scan(&bookID)
		if err == sql.ErrNoRows {
			err = pgDB.QueryRow(`
				INSERT INTO books (title, author, created_at) 
				VALUES ($1, $2, $3) RETURNING id
			`, h.Title, h.Author, time.Now()).Scan(&bookID)
			if err != nil {
				log.Printf("[SYNC WORKER] Gagal insert ke books (%s): %v", h.Title, err)
				continue
			}
		}

		var existingID int64
		var existingQuote string
		var existingNote sql.NullString
		
		err = pgDB.QueryRow(`SELECT id, quote, note FROM master WHERE note_id = $1 LIMIT 1`, h.UUID).Scan(&existingID, &existingQuote, &existingNote)
		if err == sql.ErrNoRows {
			_, err = pgDB.Exec(`
				INSERT INTO master (note_id, book_id, quote, note, epub_cfi, created_at)
				VALUES ($1, $2, $3, $4, $5, $6)
			`, h.UUID, bookID, h.Quote, h.Note, h.EpubCFI, h.CreationDate)

			if err != nil {
				log.Printf("[SYNC WORKER] Gagal insert ke master (UUID: %s): %v", h.UUID, err)
				continue
			}
			newCount++
			
			// Memotong log terminal saja, tidak memotong data asli
			logQuote := h.Quote
			if len([]rune(logQuote)) > 30 {
				logQuote = string([]rune(logQuote)[:30]) + "..."
			}
			log.Printf("[SYNC WORKER] Berhasil insert ke DB: [%s] %s", h.Title, logQuote)
		} else if err == nil {
			// Jika sudah ada, cek apakah ada perubahan text atau note
			existingNoteStr := ""
			if existingNote.Valid {
				existingNoteStr = existingNote.String
			}
			
			if existingQuote != h.Quote || existingNoteStr != h.Note {
				_, err = pgDB.Exec(`
					UPDATE master 
					SET quote = $1, note = $2, updated_at = NOW(), is_tweeted = false 
					WHERE id = $3
				`, h.Quote, h.Note, existingID)
				
				if err != nil {
					log.Printf("[SYNC WORKER] Gagal update master (UUID: %s): %v", h.UUID, err)
				} else {
					logQuote := h.Quote
					if len([]rune(logQuote)) > 30 {
						logQuote = string([]rune(logQuote)[:30]) + "..."
					}
					log.Printf("[SYNC WORKER] Terdeteksi update catatan: [%s] %s", h.Title, logQuote)
				}
			}
		}
	}

	if len(activeUUIDs) > 0 {
		res, err := pgDB.Exec(`
			UPDATE master 
			SET deleted_at = NOW(), updated_at = NOW() 
			WHERE note_id != ALL($1) AND deleted_at IS NULL
		`, pq.Array(activeUUIDs))

		if err == nil {
			deletedCount, _ := res.RowsAffected()
			if deletedCount > 0 {
				log.Printf("[SYNC WORKER] %d highlight terdeteksi telah dihapus dari Apple Books (Soft Deleted di DB).\n", deletedCount)
			}
		}
	}

	log.Printf("[SYNC WORKER] Selesai. %d highlight baru dimasukkan ke DB.\n", newCount)
}

// WORKER 2: Khusus untuk memproses Tweet (Post & Delete) dari database ke X/Twitter
func startTwitterWorker(interval int, postgresDSN string, twitterClient *gotwi.Client) {
	// Jalankan sekali saat start, lalu ikuti interval
	processTweets(postgresDSN, twitterClient)

	ticker := time.NewTicker(time.Duration(interval) * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			processTweets(postgresDSN, twitterClient)
		}
	}
}

func processTweets(postgresDSN string, twitterClient *gotwi.Client) {
	log.Println("[TWITTER WORKER] Mengecek antrean tweet...")
	
	pgDB, err := sql.Open("postgres", postgresDSN)
	if err != nil {
		log.Printf("[TWITTER WORKER] Gagal membuka PostgreSQL: %v", err)
		return
	}
	defer pgDB.Close()

	// 1. POST / UPDATE TWEET (is_tweeted = false)
	rowsToPost, err := pgDB.Query(`
		SELECT m.id, m.quote, m.note, b.title, m.tweet_id, m.note_id
		FROM master m
		JOIN books b ON m.book_id = b.id
		WHERE m.is_tweeted = false AND m.deleted_at IS NULL
	`)
	
	if err == nil {
		defer rowsToPost.Close()
		for rowsToPost.Next() {
			var id int64
			var quote, title, noteID string
			var note, tweetID sql.NullString
			
			if err := rowsToPost.Scan(&id, &quote, &note, &title, &tweetID, &noteID); err == nil {
				// Cek apakah ini UPDATE (sudah punya tweet_id lama)
				if tweetID.Valid && tweetID.String != "" && tweetID.String != "DELETED" {
					log.Printf("[TWITTER WORKER] Menghapus tweet lama (ID: %s) karena catatan diupdate...", tweetID.String)
					delReq := &types.DeleteInput{ID: tweetID.String}
					_, errDel := managetweet.Delete(context.Background(), twitterClient, delReq)
					if errDel != nil {
						log.Printf("\n❌ [TWITTER ERROR] Gagal hapus tweet lama (ID: %s) di X. Pesan: %v\n", tweetID.String, errDel)
					}
				}

				noteStr := ""
				if note.Valid {
					noteStr = note.String
				}
				tweetText := formatTweet(quote, noteStr, noteID)

				req := &types.CreateInput{Text: gotwi.String(tweetText)}
				res, err := managetweet.Create(context.Background(), twitterClient, req)
				
				if err != nil {
					log.Printf("\n❌ [TWITTER ERROR] Gagal POST tweet (ID DB %d).\n   Teks: %s\n   Pesan Error: %+v\n", id, truncateText(tweetText, 50), err)
				} else if res != nil && res.Data.ID != nil {
					newTweetID := gotwi.StringValue(res.Data.ID)
					_, _ = pgDB.Exec(`UPDATE master SET is_tweeted = true, tweet_id = $1 WHERE id = $2`, newTweetID, id)
					log.Printf("✅ [TWITTER WORKER] Berhasil post tweet baru! (Tweet ID: %s)", newTweetID)
				}
			}
		}
	}

	// 2. DELETE TWEET (deleted_at IS NOT NULL AND tweet_id VALID)
	// Kita set tweet_id = 'DELETED' setelah dihapus agar tidak diulang
	rowsToDelete, err := pgDB.Query(`
		SELECT id, tweet_id 
		FROM master 
		WHERE deleted_at IS NOT NULL AND tweet_id IS NOT NULL AND tweet_id != 'DELETED'
	`)

	if err == nil {
		defer rowsToDelete.Close()
		for rowsToDelete.Next() {
			var id int64
			var tid string
			if err := rowsToDelete.Scan(&id, &tid); err == nil {
				req := &types.DeleteInput{ID: tid}
				delRes, err := managetweet.Delete(context.Background(), twitterClient, req)
				
				if err != nil {
					log.Printf("\n❌ [TWITTER ERROR] Gagal DELETE tweet (Tweet ID: %s). Pesan: %+v\n", tid, err)
				} else if delRes != nil && delRes.Data.Deleted != nil && gotwi.BoolValue(delRes.Data.Deleted) {
					_, _ = pgDB.Exec(`UPDATE master SET tweet_id = 'DELETED' WHERE id = $1`, id)
					log.Printf("🗑️ [TWITTER WORKER] Berhasil menghapus tweet ID %s", tid)
				}
			}
		}
	}
}

func formatTweet(quote, note, noteID string) string {
	// Batasan Twitter: 280 karakter
	// URL di Twitter selalu dihitung 23 karakter (t.co)
	urlLimit := 23
	hashtag := fmt.Sprintf("#dg_%s", noteID)
	hashtagLen := len([]rune(hashtag))

	// Overhead karakter (tanda kutip, spasi, enter)
	// Asumsi format: “quote”\n“note”\n\nURL\nHashtag
	overhead := 20 + urlLimit + hashtagLen
	avail := 280 - overhead

	quoteRunes := []rune(quote)
	var noteRunes []rune
	if note != "" {
		noteRunes = []rune(note)
	}

	qLen := len(quoteRunes)
	nLen := len(noteRunes)

	keepQ := qLen
	keepN := nLen

	// Logika pemotongan proporsional jika kepanjangan
	if qLen+nLen > avail {
		half := avail / 2
		if qLen <= half {
			keepN = avail - qLen
		} else if nLen <= half {
			keepQ = avail - nLen
		} else {
			keepQ = half
			keepN = avail - half
		}
	}

	finalQuote := quote
	if qLen > keepQ && keepQ > 3 {
		finalQuote = string(quoteRunes[:keepQ-3]) + "..."
	}

	finalNote := note
	if nLen > keepN && keepN > 3 {
		finalNote = string(noteRunes[:keepN-3]) + "..."
	}

	urlStr := fmt.Sprintf("https://privatenotes.dandygarda.com/%s", noteID)

	if finalNote == "" {
		return fmt.Sprintf("“%s”\n\n%s\n%s", finalQuote, urlStr, hashtag)
	}
	return fmt.Sprintf("“%s”\n“%s”\n\n%s\n%s", finalQuote, finalNote, urlStr, hashtag)
}

func truncateText(text string, limit int) string {
	runes := []rune(text)
	if len(runes) > limit {
		return string(runes[:limit]) + "..."
	}
	return text
}
