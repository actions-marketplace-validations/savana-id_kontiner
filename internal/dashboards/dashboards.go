package dashboards

// Planned lists metrics that dashboards already display but the exporter does
// not emit yet, with the ticket that will provide each one. When a metric is
// implemented it must be removed from this list (a test rejects a metric that
// is both exported and planned). Label sets avoid per-operation identifiers so
// rollouts do not inflate Prometheus series.
var Planned = map[string]string{
	// Node capacity (labels: worker, resource=cpu|memory).
	"kontiner_node_allocatable": "KON-4.4",
	"kontiner_node_allocated":   "KON-4.4",
	// Workloads (labels: workload, state=desired|running|ready; probe).
	"kontiner_workload_replicas":             "KON-4.4",
	"kontiner_instance_restarts_total":       "KON-4.4",
	"kontiner_instance_probe_failures_total": "KON-4.4",
	// Volumes (labels: worker, volume).
	"kontiner_volume_used_bytes": "KON-4.4",
	// Service and ingress (labels: service; worker, state=desired|applied; status).
	"kontiner_service_ready_backends":    "KON-4.4",
	"kontiner_ingress_config_generation": "KON-4.4",
	"kontiner_ingress_requests_total":    "KON-4.4",
	// Control plane API (labels: code).
	"kontiner_api_requests_total": "KON-4.4",
}

// External lists metrics exposed by dependencies rather than the Kontiner
// exporter: etcd's own metrics and Prometheus's per-target `up`.
var External = map[string]bool{
	"up":                                    true,
	"etcd_server_has_leader":                true,
	"etcd_server_leader_changes_seen_total": true,
	"etcd_mvcc_db_total_size_in_bytes":      true,
}

var workloadVar = Var{Name: "workload", Label: "Workload", DS: Loki, Query: "label_values(workload)"}

func prom(title, typ, unit string, w, h int, desc string, targets ...Target) Panel {
	return Panel{Title: title, Type: typ, DS: Prometheus, Unit: unit, W: w, H: h, Description: desc, Targets: targets}
}

// All returns every built-in dashboard.
func All() []Dashboard {
	return []Dashboard{
		{
			UID: "kontiner-cluster", Title: "Kontiner / Cluster dan node", Tags: []string{"kontiner", "cluster"},
			Panels: []Panel{
				prom("Agent aktif", "stat", "", 6, 4, "Jumlah agent worker yang melayani /metrics.",
					Target{Expr: `sum(kontiner_agent_up)`}),
				prom("Worker dapat dijadwalkan", "stat", "", 6, 4, "Worker yang menerima placement baru.",
					Target{Expr: `sum(kontiner_scheduler_node_schedulable)`}),
				prom("Worker cordon/drain/fenced", "stat", "", 6, 4, "Worker terdaftar yang tidak menerima placement baru.",
					Target{Expr: `count(kontiner_scheduler_node_schedulable == 0) or vector(0)`}),
				prom("Target scrape turun", "stat", "", 6, 4, "Target Prometheus dari discovery Kontiner yang gagal di-scrape.",
					Target{Expr: `count(up{job="kontiner"} == 0) or vector(0)`}),
				prom("Umur heartbeat", "timeseries", "s", 12, 8, "Detik sejak heartbeat terakhir per worker.",
					Target{Expr: `time() - kontiner_worker_last_heartbeat_timestamp_seconds`, Legend: "{{worker}}"}),
				prom("Disk bebas", "timeseries", "bytes", 12, 8, "Disk bebas yang terakhir dilaporkan worker.",
					Target{Expr: `kontiner_worker_reported_disk_free_bytes`, Legend: "{{worker}}"}),
				prom("Worker tekanan disk", "stat", "", 24, 4, "Worker yang melaporkan tekanan disk: tidak menerima placement atau staging move baru.",
					Target{Expr: `sum(kontiner_worker_disk_pressure) or vector(0)`}),
				prom("Sisa masa sertifikat worker", "timeseries", "d", 24, 6, "Hari sampai sertifikat client worker kedaluwarsa. Perpanjangan otomatis berjalan setelah dua pertiga masa berlaku; di bawah 60 hari berarti perpanjangan gagal berulang.",
					Target{Expr: `(kontiner_worker_certificate_expiry_timestamp_seconds - time()) / 86400`, Legend: "{{worker}}"}),
				prom("CPU logis agent", "timeseries", "short", 12, 8, "CPU logis yang tersedia untuk proses agent.",
					Target{Expr: `kontiner_agent_available_logical_cpus`, Legend: "{{worker}}"}),
				prom("Kapasitas teralokasi", "timeseries", "percentunit", 12, 8, "Rasio resource teralokasi terhadap allocatable per worker.",
					Target{Expr: `kontiner_node_allocated / kontiner_node_allocatable`, Legend: "{{worker}} {{resource}}"}),
			},
		},
		{
			UID: "kontiner-workloads", Title: "Kontiner / Workload dan instance", Tags: []string{"kontiner", "workload"},
			Vars: []Var{workloadVar},
			Panels: []Panel{
				prom("Replika", "timeseries", "short", 24, 8, "Replika desired, running, dan ready per workload.",
					Target{Expr: `kontiner_workload_replicas{workload=~"$workload"}`, Legend: "{{workload}} {{state}}"}),
				prom("Restart instance", "timeseries", "short", 12, 8, "Restart instance per workload.",
					Target{Expr: `sum by (workload) (increase(kontiner_instance_restarts_total{workload=~"$workload"}[$__rate_interval]))`, Legend: "{{workload}}"}),
				prom("Probe gagal", "timeseries", "short", 12, 8, "Kegagalan probe per workload dan jenis probe.",
					Target{Expr: `sum by (workload, probe) (increase(kontiner_instance_probe_failures_total{workload=~"$workload"}[$__rate_interval]))`, Legend: "{{workload}} {{probe}}"}),
				{Title: "Log workload", Type: "logs", DS: Loki, W: 24, H: 10, Description: "Log terbaru dari Loki untuk workload terpilih.",
					Targets: []Target{{Expr: `{workload=~"${workload:regex}"}`}}},
			},
		},
		{
			UID: "kontiner-volumes", Title: "Kontiner / Volume dan move", Tags: []string{"kontiner", "volume"},
			Panels: []Panel{
				prom("Move berjalan", "stat", "", 8, 4, "Move yang belum selesai (pending, running, aborting).",
					Target{Expr: `sum(kontiner_volume_moves{phase=~"Pending|Running|Aborting"})`}),
				prom("Move gagal/dibatalkan", "stat", "", 8, 4, "Move dengan hasil Failed atau Aborted yang masih tersimpan.",
					Target{Expr: `sum(kontiner_volume_moves{phase=~"Failed|Aborted"})`}),
				prom("Move berhasil", "stat", "", 8, 4, "Move dengan hasil Succeeded yang masih tersimpan.",
					Target{Expr: `sum(kontiner_volume_moves{phase="Succeeded"})`}),
				prom("Move per fase", "timeseries", "short", 12, 8, "Jumlah move tersimpan per fase.",
					Target{Expr: `kontiner_volume_moves`, Legend: "{{phase}}"}),
				prom("Generasi volume", "timeseries", "short", 12, 8, "Generasi kepemilikan volume lokal per worker; naik setiap move ter-commit.",
					Target{Expr: `kontiner_volume_generation`, Legend: "{{worker}} {{volume}}"}),
				prom("Pemakaian volume", "timeseries", "bytes", 24, 8, "Ruang yang dipakai tiap volume bernama.",
					Target{Expr: `kontiner_volume_used_bytes`, Legend: "{{worker}} {{volume}}"}),
			},
		},
		{
			UID: "kontiner-ingress", Title: "Kontiner / Service, Ingress, dan NGINX", Tags: []string{"kontiner", "ingress"},
			Panels: []Panel{
				prom("Service tanpa backend (503)", "stat", "", 8, 4, "Service yang tidak punya backend ready sehingga NGINX mengembalikan 503.",
					Target{Expr: `count(kontiner_service_ready_backends == 0) or vector(0)`}),
				prom("Ingress tertinggal", "stat", "", 8, 4, "Ingress yang generasi konfigurasi terapannya di bawah generasi yang diminta.",
					Target{Expr: `count(kontiner_ingress_config_generation{state="applied"} < on (worker) kontiner_ingress_config_generation{state="desired"}) or vector(0)`}),
				prom("Request 5xx", "stat", "reqps", 8, 4, "Laju respons 5xx dari NGINX.",
					Target{Expr: `sum(rate(kontiner_ingress_requests_total{status=~"5.."}[$__rate_interval])) or vector(0)`}),
				prom("Backend ready per Service", "timeseries", "short", 12, 8, "Endpoint ready generasi terkini per Service.",
					Target{Expr: `kontiner_service_ready_backends`, Legend: "{{service}}"}),
				prom("Generasi konfigurasi ingress", "timeseries", "short", 12, 8, "Generasi yang diminta controller dan yang sudah diterapkan NGINX.",
					Target{Expr: `kontiner_ingress_config_generation`, Legend: "{{worker}} {{state}}"}),
				prom("Request per status", "timeseries", "reqps", 24, 8, "Laju request NGINX per kode status.",
					Target{Expr: `sum by (status) (rate(kontiner_ingress_requests_total[$__rate_interval]))`, Legend: "{{status}}"}),
			},
		},
		{
			UID: "kontiner-scaling", Title: "Kontiner / Scaling dan HPA", Tags: []string{"kontiner", "scaling"},
			Vars: []Var{workloadVar},
			Panels: []Panel{
				prom("Utilisasi CPU terhadap target", "timeseries", "percentunit", 12, 8, "Utilisasi CPU terhadap request, dibanding target HPA.",
					Target{Expr: `kontiner_hpa_cpu_utilization_ratio{workload=~"$workload"}`, Legend: "{{workload}} aktual"},
					Target{Expr: `kontiner_hpa_target_cpu_utilization_ratio{workload=~"$workload"}`, Legend: "{{workload}} target"}),
				prom("Replika HPA", "timeseries", "short", 12, 8, "Replika saat ini dan yang diinginkan HPA.",
					Target{Expr: `kontiner_hpa_replicas{workload=~"$workload"}`, Legend: "{{workload}} {{state}}"}),
				prom("Pemakaian CPU container", "timeseries", "short", 12, 8, "Core CPU terpakai per workload (dari cgroup).",
					Target{Expr: `sum by (workload) (rate(kontiner_container_cpu_usage_seconds_total{workload=~"$workload"}[$__rate_interval]))`, Legend: "{{workload}}"}),
				prom("Memori container", "timeseries", "bytes", 12, 8, "Memori terpakai per workload (dari cgroup).",
					Target{Expr: `sum by (workload) (kontiner_container_memory_bytes{workload=~"$workload"})`, Legend: "{{workload}}"}),
				prom("Kapasitas tertunda", "timeseries", "short", 24, 6, "Replika yang diinginkan HPA tetapi tidak dapat ditempatkan scheduler.",
					Target{Expr: `kontiner_hpa_pending_replicas{workload=~"$workload"}`, Legend: "{{workload}}"}),
				prom("Rekomendasi vertikal: CPU", "timeseries", "short", 12, 8, "Request/limit CPU per replika: saat ini vs rekomendasi.",
					Target{Expr: `kontiner_vertical_cpu_cores{workload=~"$workload"}`, Legend: "{{workload}} {{bound}} {{source}}"}),
				prom("Rekomendasi vertikal: memori", "timeseries", "bytes", 12, 8, "Request/limit memori per replika: saat ini vs rekomendasi.",
					Target{Expr: `kontiner_vertical_memory_bytes{workload=~"$workload"}`, Legend: "{{workload}} {{bound}} {{source}}"}),
				prom("Workload perlu resize", "stat", "", 24, 4, "Workload yang rekomendasinya berbeda cukup jauh dari resource saat ini.",
					Target{Expr: `sum(kontiner_vertical_resize_recommended{workload=~"$workload"}) or vector(0)`}),
			},
		},
		{
			UID: "kontiner-control-plane", Title: "Kontiner / Control plane", Tags: []string{"kontiner", "control-plane"},
			Panels: []Panel{
				prom("etcd punya leader", "stat", "", 6, 4, "1 jika anggota etcd melihat leader.",
					Target{Expr: `min(etcd_server_has_leader)`}),
				prom("Pergantian leader etcd (1 jam)", "stat", "", 6, 4, "Pergantian leader dalam satu jam terakhir.",
					Target{Expr: `sum(increase(etcd_server_leader_changes_seen_total[1h]))`}),
				prom("Ukuran DB etcd", "stat", "bytes", 6, 4, "Ukuran database backend etcd.",
					Target{Expr: `max(etcd_mvcc_db_total_size_in_bytes)`}),
				prom("Operasi aktif", "stat", "", 6, 4, "Operasi yang belum mencapai fase akhir.",
					Target{Expr: `sum(kontiner_operations{phase=~"Pending|Running|Aborting"})`}),
				prom("Operasi per fase", "timeseries", "short", 12, 8, "Jumlah operasi tersimpan per fase.",
					Target{Expr: `kontiner_operations`, Legend: "{{phase}}"}),
				prom("Request API per kode", "timeseries", "reqps", 12, 8, "Laju request API master per kode status.",
					Target{Expr: `sum by (code) (rate(kontiner_api_requests_total[$__rate_interval]))`, Legend: "{{code}}"}),
			},
		},
		{
			UID: "kontiner-vault-demo", Title: "Kontiner / Demo Vault", Tags: []string{"kontiner", "vault", "demo"},
			Panels: []Panel{
				{Title: "Verifikasi env saat startup", Type: "logs", DS: Loki, W: 12, H: 9,
					Description: "Hasil pemeriksaan dua variabel Vault oleh workload check-env. Pemeriksaan berjalan setiap kali instance dibuat.",
					Targets:     []Target{{Expr: `{box="vault-demo", workload="check-env"} |= "vault env check:"`}}},
				{Title: "Sinkronisasi diterapkan", Type: "logs", DS: Loki, W: 12, H: 9,
					Description: "Versi Vault yang berhasil disimpan oleh Kontiner. Operator mencatatnya saat ada pembaruan Secret.",
					Targets:     []Target{{Expr: `{box=~"plugin-.+", workload="operator"} |= "secret sync applied: target_box=vault-demo "`}}},
				{Title: "Sinkronisasi tertunda", Type: "logs", DS: Loki, W: 24, H: 9,
					Description: "Kegagalan yang dicatat operator sebelum mencoba lagi. Saat startup, operator dapat menunggu Box demo tersedia.",
					Targets:     []Target{{Expr: `{box=~"plugin-.+", workload="operator"} |= "secret sync delayed: target_box=vault-demo "`}}},
			},
		},
		{
			UID: "kontiner-logs", Title: "Kontiner / Log", Tags: []string{"kontiner", "logs"},
			Vars: []Var{workloadVar},
			Panels: []Panel{
				{Title: "Log workload", Type: "logs", DS: Loki, W: 24, H: 20, Description: "Log historis dari Loki. Saat Loki tidak tersedia, `kt logs NAME` membaca log terbaru dari worker.",
					Targets: []Target{{Expr: `{workload=~"${workload:regex}"}`}}},
			},
		},
	}
}
