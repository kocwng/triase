# Runbook Triase

Catatan singkat untuk menjalankan Triase di satu mesin, untuk toko kecil yang CS-nya dibantu, bukan diganti. Triase cuma mengurutkan queue dan menulis draf balasan. Yang mengirim balasan tetap manusia.

## Menyalakan pertama kali

```bash
cd deploy
cp .env.example .env    # isi token dan secret, masing-masing dari: openssl rand -hex 32
docker compose up -d
docker compose logs -f llama    # unduhan model pertama sekitar 2,5 GB
```

Selama model belum siap, Triase tetap jalan dan semua pesan dapat hasil rules. Begitu llama-server hidup, hasil LLM mulai menyusul.

Cek dari mesin yang sama:

```bash
curl -s localhost:8090/readyz
curl -s -H "Authorization: Bearer $METRICS_TOKEN" localhost:8090/metrics | grep triase_answered
```

Port 8090 sengaja cuma dibuka di 127.0.0.1. Kalau helpdesk ada di luar mesin ini, pasang reverse proxy dengan TLS (Caddy atau nginx) di depannya, lalu isi `REAL_IP_HEADER=X-Forwarded-For` supaya rate limit melihat IP client yang benar.

Docker di Mac tidak bisa memakai GPU, jadi llama-server di dalam container akan sangat lambat. Di Mac lebih baik jalankan `make model` di host, matikan service `llama`, dan isi `LLM_URL=http://host.docker.internal:8081`.

## Yang dipantau

| Metric | Normal | Perlu dilihat kalau |
|---|---|---|
| `triase_queue_depth` | naik turun, kembali ke 0 | terus naik lebih dari 10 menit |
| `triase_breaker_open` | 0 | 1 lebih dari 5 menit (model mati atau terlalu lambat) |
| `triase_answered_total{source="llm"}` dibagi total | tinggi di jam sepi | turun drastis di luar jam ramai |
| `histogram_quantile(0.9, triase_llm_latency_seconds_bucket)` | di bawah SLA | mendekati SLA |
| `triase_store_errors_total` | 0 | bertambah (disk penuh atau file DB rusak) |
| `triase_callback_outbox_depth` | 0 | terus naik (helpdesk tidak bisa dihubungi) |
| `triase_webhook_requests_total{result="bad_signature"}` | 0 | bertambah (secret beda atau ada yang iseng) |

`/healthz` cuma menjawab "proses masih hidup". `/readyz` mengecek database dan menjawab 503 waktu service sedang shutdown. Model yang mati tidak membuat `/readyz` gagal, karena di twopass pesan tetap dapat hasil rules.

## Kejadian yang sudah terpikir

**Model mati atau lambat.** Breaker terbuka, semua pesan baru dapat hasil rules, dan ticket di queue menunggu. Cek `docker compose logs llama`. Setelah model hidup lagi, breaker menutup sendiri setelah cooldown dan ticket yang SLA-nya belum lewat masih di-upgrade.

**Restart atau deploy ulang.** `docker compose up -d --build triase` aman. Waktu SIGTERM, Triase berhenti menerima request, menunggu call LLM yang sedang jalan sampai `DRAIN_TIMEOUT` (default 20 detik), lalu mati. Ticket yang belum selesai tetap pending di SQLite dan diantrekan ulang waktu boot. Log boot menulis `re-queued pending tickets from the last run` beserta jumlahnya.

**Helpdesk tidak bisa dihubungi.** Callback tertahan di outbox (tabel di SQLite), di-retry dengan backoff sampai 8 kali, lalu dibuang dan dihitung di `triase_callbacks_total{result="dropped"}`. Response 4xx selain 408 dan 429 tidak di-retry.

**Disk penuh.** Tanda awalnya `triase_store_errors_total` naik. Hapus backup lama atau turunkan `RETENTION`. Purge jalan setiap `PURGE_EVERY` (default 1 jam).

## Backup

Image Triase distroless tanpa shell, jadi backup pakai container sementara:

```bash
docker run --rm -v deploy_triase-data:/data alpine sh -c \
  "apk add -q sqlite && sqlite3 /data/triase.db \".backup /data/backup-$(date +%F).db\""
```

Nama volume-nya tergantung nama folder compose. Cek dengan `docker volume ls`. Ingat, backup juga berisi pesan pelanggan, jadi ikut aturan retention yang sama.

## Ganti secret

Untuk webhook: set secret baru di helpdesk dan di `.env` pada waktu yang sama, lalu `docker compose up -d triase`. Selama jeda itu webhook dapat 401 dan biasanya di-retry oleh helpdesk. Token API dan admin cukup diganti di `.env` lalu restart.

## Masa shadow

Satu sampai dua minggu pertama, jalankan dengan `SHADOW=true`. Agent bekerja seperti biasa. Helpdesk mengirim `message.created` untuk setiap pesan masuk dan `ticket.resolved` berisi keputusan akhir agent. Triase menyimpan hasilnya tapi tidak mengirim callback apa pun.

Di akhir masa shadow:

```bash
curl -s -H "Authorization: Bearer $ADMIN_TOKEN" "localhost:8090/admin/export?text=1" > shadow.jsonl
go run ./cmd/eval -provider rules -data shadow.jsonl -label shadow-rules
```

Teks di file export sudah di-mask (email, nomor HP, nomor rekening atau VA). Label diambil dari keputusan agent, jadi sebelum dipakai sebagai angka, cek ulang sebagian label itu terhadap `data/LABELING.md`. Agent yang sibuk kadang memilih kategori seadanya.

Pindah ke live cukup dengan `SHADOW=false` dan `CALLBACK_URL` terisi, lalu restart.
