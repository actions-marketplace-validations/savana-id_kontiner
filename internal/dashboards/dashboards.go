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
	// Service and ingress (labels: service; worker, state=desired|applied; status).
	"kontiner_service_ready_backends":    "KON-4.4",
	"kontiner_ingress_config_generation": "KON-4.4",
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

// The Box, Workload, and instance pickers list what the master records
// (kontiner_* series), not only what has logged.
var (
	boxVar          = Var{Name: "box", Label: "Box", DS: Prometheus, Query: `label_values(kontiner_box_revision, box)`}
	boxWorkloadVar  = Var{Name: "workload", Label: "Workload", DS: Prometheus, Query: `label_values(kontiner_workload_replicas{box=~"$box"}, workload)`}
	instanceVar     = Var{Name: "instance", Label: "Instance", DS: Prometheus, Query: `label_values(kontiner_instance_info{box=~"$box", workload=~"$workload"}, instance_id)`}
	sel             = `box=~"$box", workload=~"$workload"`
	instSel         = sel + `, instance_id=~"$instance"`
	rolloutAnnotate = Annotation{Name: "Rollout", DS: Prometheus, Color: "blue", Title: "Revisi baru Box {{box}}",
		Expr: `changes(kontiner_box_revision{state="desired", box=~"$box"}[2m]) > 0`}
	crashAnnotate = Annotation{Name: "Instance gagal", DS: Loki, Color: "red",
		Expr: `{box=~"${box:regex}", workload=~"${workload:regex}"} |~ "^\\S+ event: (exited unexpectedly|killed|failed to start)"`}
)

// traefikLog parses the Traefik JSON access log that workers ship to Loki
// (records are "TIME stdout: {json}"), keeping the Ingresses of the chosen
// Boxes: Traefik names each "BOX_INGRESS@http".
const traefikLog = `{box="traefik", workload="traefik"} |~ "^\\S+ stdout: \\{" | regexp "^\\S+ stdout: (?P<entry>.+)$" | line_format "{{.entry}}" | json | __error__="" | ServiceName=~"(${box:regex})_.+@http"`

// trafficPanels show requests, errors, and latency per Ingress from the
// Traefik access log.
func trafficPanels() []Panel {
	loki := func(title, typ, unit string, w, h int, desc string, targets ...Target) Panel {
		return Panel{Title: title, Type: typ, DS: Loki, Unit: unit, W: w, H: h, Description: desc, Targets: targets}
	}
	q := func(p string) Target {
		return Target{Expr: `quantile_over_time(` + p + `, ` + traefikLog + ` | unwrap Duration [$__auto]) by (ServiceName)`, Legend: "{{ServiceName}} p" + p[2:]}
	}
	return []Panel{
		loki("Request per Ingress", "timeseries", "reqps", 12, 8, "Request per detik per Ingress, dari access log Traefik (nama BOX_INGRESS@http).",
			Target{Expr: `sum by (ServiceName) (rate(` + traefikLog + ` [$__auto]))`, Legend: "{{ServiceName}}"}),
		loki("Rasio error 5xx", "timeseries", "percentunit", 12, 8, "Bagian request yang dijawab 5xx (termasuk 502/503 saat tidak ada backend ready).",
			Target{Expr: `sum by (ServiceName) (rate(` + traefikLog + ` | DownstreamStatus >= 500 [$__auto])) / sum by (ServiceName) (rate(` + traefikLog + ` [$__auto]))`, Legend: "{{ServiceName}}"}),
		loki("Latensi", "timeseries", "ns", 12, 8, "Durasi request di Traefik (sampai backend menjawab): p50, p95, p99.",
			q("0.50"), q("0.95"), q("0.99")),
		loki("Request per status", "timeseries", "reqps", 12, 8, "Request per detik per kode status.",
			Target{Expr: `sum by (DownstreamStatus) (rate(` + traefikLog + ` [$__auto]))`, Legend: "{{DownstreamStatus}}"}),
	}
}

func workloadsDashboard() Dashboard {
	var panels []Panel
	panels = append(panels,
		prom("Box", "stat", "", 6, 4, "Box yang tercatat di master.",
			Target{Expr: `count(kontiner_box_revision{state="desired", box=~"$box"}) or vector(0)`}),
		prom("Workload", "stat", "", 6, 4, "Workload dari Box terpilih.",
			Target{Expr: `count(kontiner_workload_replicas{state="desired", ` + sel + `}) or vector(0)`}),
		prom("Instance ready", "stat", "", 6, 4, "Instance yang lolos readiness.",
			Target{Expr: `sum(kontiner_workload_replicas{state="ready", ` + sel + `}) or vector(0)`}),
		prom("Replika belum ready", "stat", "", 6, 4, "Replika yang diinginkan tetapi belum ready: sedang rollout, gagal, atau tidak dapat ditempatkan.",
			Target{Expr: `clamp_min(sum(kontiner_workload_replicas{state="desired", ` + sel + `}) - sum(kontiner_workload_replicas{state="ready", ` + sel + `}), 0) or vector(0)`}),
		Panel{Title: "Workload", Type: "table", DS: Prometheus, W: 24, H: 9,
			Description: "Setiap workload: replika, pemakaian CPU dan memori semua instance-nya, dan request per replika.",
			Targets: []Target{
				{Expr: `sum by (box, workload) (kontiner_workload_replicas{state="desired", ` + sel + `})`},
				{Expr: `sum by (box, workload) (kontiner_workload_replicas{state="ready", ` + sel + `})`},
				{Expr: `sum by (box, workload) (kontiner_instance_cpu_cores{` + sel + `})`},
				{Expr: `sum by (box, workload) (kontiner_workload_resources{resource="cpu", bound="request", ` + sel + `} * on (box, workload) kontiner_workload_replicas{state="desired"})`},
				{Expr: `sum by (box, workload) (kontiner_instance_memory_bytes{` + sel + `})`},
				{Expr: `sum by (box, workload) (kontiner_workload_resources{resource="memory", bound="limit", ` + sel + `} * on (box, workload) kontiner_workload_replicas{state="desired"})`},
			},
			Labels: []Column{{Field: "box", Title: "Box"}, {Field: "workload", Title: "Workload"}},
			Columns: []Column{
				{Field: "Value #A", Title: "Desired"}, {Field: "Value #B", Title: "Ready"},
				{Field: "Value #C", Title: "CPU", Unit: "short"}, {Field: "Value #D", Title: "CPU request", Unit: "short"},
				{Field: "Value #E", Title: "Memori", Unit: "bytes"}, {Field: "Value #F", Title: "Limit memori", Unit: "bytes"},
			}},
		Panel{Title: "Instance", Type: "table", DS: Prometheus, W: 24, H: 10,
			Description: "Setiap instance: worker, revisi, fase (Pending, Starting, Running, Ready, Stopping, Stopped, Failed), CPU, dan memori.",
			Targets: []Target{
				{Expr: `kontiner_instance_info{` + instSel + `}`},
				{Expr: `sum by (box, workload, instance_id) (kontiner_instance_cpu_cores{` + instSel + `})`},
				{Expr: `sum by (box, workload, instance_id) (kontiner_instance_memory_bytes{` + instSel + `})`},
			},
			Labels: []Column{{Field: "box", Title: "Box"}, {Field: "workload", Title: "Workload"}, {Field: "instance_id", Title: "Instance"},
				{Field: "worker", Title: "Worker"}, {Field: "revision", Title: "Revisi"}, {Field: "phase", Title: "Fase"}},
			Columns: []Column{{Field: "Value #B", Title: "CPU", Unit: "short"}, {Field: "Value #C", Title: "Memori", Unit: "bytes"}}},
		prom("CPU per workload", "timeseries", "short", 12, 8, "Core CPU terpakai semua instance workload, dan total request-nya.",
			Target{Expr: `sum by (box, workload) (kontiner_instance_cpu_cores{` + sel + `})`, Legend: "{{box}}/{{workload}}"},
			Target{Expr: `sum by (box, workload) (kontiner_workload_resources{resource="cpu", bound="request", ` + sel + `} * on (box, workload) kontiner_workload_replicas{state="desired"})`, Legend: "{{box}}/{{workload}} request"}),
		prom("Memori per workload", "timeseries", "bytes", 12, 8, "Memori terpakai semua instance workload, dan total limit-nya.",
			Target{Expr: `sum by (box, workload) (kontiner_instance_memory_bytes{` + sel + `})`, Legend: "{{box}}/{{workload}}"},
			Target{Expr: `sum by (box, workload) (kontiner_workload_resources{resource="memory", bound="limit", ` + sel + `} * on (box, workload) kontiner_workload_replicas{state="desired"})`, Legend: "{{box}}/{{workload}} limit"}),
		prom("CPU per instance", "timeseries", "short", 12, 8, "Core CPU per instance, seperti dilaporkan worker.",
			Target{Expr: `kontiner_instance_cpu_cores{` + instSel + `}`, Legend: "{{instance_id}}"}),
		prom("Memori per instance", "timeseries", "bytes", 12, 8, "Memori per instance, seperti dilaporkan worker.",
			Target{Expr: `kontiner_instance_memory_bytes{` + instSel + `}`, Legend: "{{instance_id}}"}),
		prom("Replika", "timeseries", "short", 12, 8, "Replika desired, running, dan ready per workload.",
			Target{Expr: `kontiner_workload_replicas{` + sel + `}`, Legend: "{{box}}/{{workload}} {{state}}"}),
		Panel{Title: "Instance gagal", Type: "timeseries", DS: Loki, Unit: "short", W: 12, H: 8,
			Description: "Instance yang keluar tanpa diminta, dibunuh karena kehabisan memori, atau gagal start (dari event instance).",
			Targets:     []Target{{Expr: `sum by (workload) (count_over_time({box=~"${box:regex}", workload=~"${workload:regex}"} |~ "^\\S+ event: (exited unexpectedly|killed|failed to start)" [$__auto]))`, Legend: "{{workload}}"}}},
	)
	panels = append(panels, trafficPanels()...)
	panels = append(panels,
		Panel{Title: "Event", Type: "logs", DS: Loki, W: 24, H: 10,
			Description: "Event instance dari Kontiner: started, ready, stopping, stopped, exited unexpectedly, killed: out of memory, failed to start. `kt logs` juga menampilkannya.",
			Targets:     []Target{{Expr: `{box=~"${box:regex}", workload=~"${workload:regex}"} |~ "^\\S+ event: "`}}},
		Panel{Title: "Log workload", Type: "logs", DS: Loki, W: 24, H: 10, Description: "Log terbaru dari Loki untuk workload terpilih.",
			Targets: []Target{{Expr: `{box=~"${box:regex}", workload=~"${workload:regex}"}`}}},
	)
	return Dashboard{
		UID: "kontiner-workloads", Title: "Kontiner / Box, workload, dan instance", Tags: []string{"kontiner", "workload"},
		Vars:        []Var{boxVar, boxWorkloadVar, instanceVar},
		Annotations: []Annotation{rolloutAnnotate, crashAnnotate},
		Panels:      panels,
	}
}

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
				prom("Umur heartbeat", "timeseries", "s", 24, 6, "Detik sejak heartbeat terakhir per worker.",
					Target{Expr: `time() - kontiner_worker_last_heartbeat_timestamp_seconds`, Legend: "{{worker}}"}),
				prom("CPU host", "timeseries", "percentunit", 12, 8, "Core CPU terpakai di seluruh host dibanding jumlah core, termasuk proses di luar Kontiner. Kosong bila worker diam atau belum mengukur.",
					Target{Expr: `kontiner_worker_host_cpu_used_cores / kontiner_worker_host_cpu_cores`, Legend: "{{worker}}"}),
				prom("RAM host", "timeseries", "percentunit", 12, 8, "RAM terpakai di seluruh host dibanding RAM terpasang, termasuk proses di luar Kontiner. Kosong bila worker diam atau belum mengukur.",
					Target{Expr: `kontiner_worker_host_memory_used_bytes / kontiner_worker_host_memory_bytes`, Legend: "{{worker}}"}),
				prom("Disk terpakai", "timeseries", "percentunit", 12, 8, "Bagian yang terpakai dari filesystem direktori data worker.",
					Target{Expr: `1 - kontiner_worker_reported_disk_free_bytes / kontiner_worker_disk_size_bytes`, Legend: "{{worker}}"}),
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
		workloadsDashboard(),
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
				prom("Pemakaian volume", "timeseries", "bytes", 24, 8, "Ruang yang dipakai tiap volume bernama, dan batasnya bila ada. Kosong bila kuota Btrfs di worker tidak aktif.",
					Target{Expr: `kontiner_volume_used_bytes`, Legend: "{{worker}} {{volume}}"},
					Target{Expr: `kontiner_volume_limit_bytes`, Legend: "{{worker}} {{volume}} batas"}),
			},
		},
		{
			UID: "kontiner-ingress", Title: "Kontiner / Service dan Ingress", Tags: []string{"kontiner", "ingress"},
			Vars: []Var{boxVar},
			Panels: append([]Panel{
				prom("Service tanpa backend (503)", "stat", "", 12, 4, "Service yang tidak punya backend ready sehingga Traefik mengembalikan 503.",
					Target{Expr: `count(kontiner_service_ready_backends == 0) or vector(0)`}),
				prom("Ingress tertinggal", "stat", "", 12, 4, "Ingress yang generasi konfigurasi terapannya di bawah generasi yang diminta.",
					Target{Expr: `count(kontiner_ingress_config_generation{state="applied"} < on (worker) kontiner_ingress_config_generation{state="desired"}) or vector(0)`}),
				prom("Backend ready per Service", "timeseries", "short", 12, 8, "Endpoint ready generasi terkini per Service.",
					Target{Expr: `kontiner_service_ready_backends`, Legend: "{{service}}"}),
				prom("Generasi konfigurasi ingress", "timeseries", "short", 12, 8, "Generasi yang diminta controller dan yang sudah diterapkan Traefik.",
					Target{Expr: `kontiner_ingress_config_generation`, Legend: "{{worker}} {{state}}"}),
			}, trafficPanels()...),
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
