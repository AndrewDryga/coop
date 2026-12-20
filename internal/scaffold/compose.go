package scaffold

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/project"
)

// ComposeServices is the menu of sibling services `coop init` can scaffold into
// .agent/compose.yml — what the interactive prompt offers and what --services accepts.
var ComposeServices = []string{
	"postgres", "mysql", "mariadb", "mongodb", "redis", "valkey", "memcached", "rabbitmq", "opensearch", "mailpit",
}

// composeUnit is one service's compose block plus the named volume it declares.
type composeUnit struct {
	service string // the Compose service name this catalog entry writes
	ports   []int  // the ports agents use, main one first; a filtered box's rule allows each
	image   string // the image it writes, so an existing service of the same name can be recognised
	block   string // the indented "  <name>:" service definition (with a trailing newline)
	volume  string // the named volume to declare under volumes:, or ""
	note    string // an optional header note (e.g. the connection-string hint)
}

var composeCatalog = map[string]composeUnit{
	"postgres": {
		service: "db",
		ports:   []int{5432},
		image:   "postgres:",
		block: `  db:
    image: postgres:18
    environment:
      POSTGRES_USER: postgres
      POSTGRES_PASSWORD: dev-password
      POSTGRES_DB: app_dev
    volumes: ["pgdata:/var/lib/postgresql"]
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -U postgres"]
      interval: 2s
      timeout: 3s
      retries: 15
`,
		volume: "pgdata",
		note:   "# Postgres in the box:\n# DATABASE_URL=postgres://postgres:dev-password@db:5432/app_dev",
	},
	"redis": {
		service: "redis",
		ports:   []int{6379},
		image:   "redis:",
		block: `  redis:
    image: redis:8
    volumes: ["redisdata:/data"]
    healthcheck:
      test: ["CMD", "redis-cli", "ping"]
      interval: 2s
      timeout: 3s
      retries: 15
`,
		volume: "redisdata",
		note:   "# Redis in the box:\n# REDIS_URL=redis://redis:6379",
	},
	"mysql": {
		service: "mysql",
		ports:   []int{3306},
		image:   "mysql:",
		// mysqladmin ping answers only once the real server listens on TCP; the first start's
		// setup server does not, so the service is not healthy before its database exists.
		block: `  mysql:
    image: mysql:9
    environment:
      MYSQL_ROOT_PASSWORD: dev-password
      MYSQL_DATABASE: app_dev
    volumes: ["mysqldata:/var/lib/mysql"]
    healthcheck:
      test: ["CMD", "mysqladmin", "ping", "-h", "127.0.0.1"]
      interval: 2s
      timeout: 3s
      retries: 15
      start_period: 60s
`,
		volume: "mysqldata",
		note:   "# MySQL in the box:\n# DATABASE_URL=mysql://root:dev-password@mysql:3306/app_dev",
	},
	"mariadb": {
		service: "mariadb",
		ports:   []int{3306},
		image:   "mariadb:",
		block: `  mariadb:
    image: mariadb:12
    environment:
      MARIADB_ROOT_PASSWORD: dev-password
      MARIADB_DATABASE: app_dev
    volumes: ["mariadbdata:/var/lib/mysql"]
    healthcheck:
      test: ["CMD", "healthcheck.sh", "--connect", "--innodb_initialized"]
      interval: 2s
      timeout: 3s
      retries: 15
      start_period: 60s
`,
		volume: "mariadbdata",
		note:   "# MariaDB in the box:\n# DATABASE_URL=mysql://root:dev-password@mariadb:3306/app_dev",
	},
	"mongodb": {
		service: "mongodb",
		ports:   []int{27017},
		image:   "mongo:",
		block: `  mongodb:
    image: mongo:9
    volumes: ["mongodata:/data/db"]
    healthcheck:
      test: ["CMD", "mongosh", "--quiet", "--eval", "db.adminCommand('ping')"]
      interval: 2s
      timeout: 5s
      retries: 15
      start_period: 30s
`,
		volume: "mongodata",
		note:   "# MongoDB in the box:\n# MONGODB_URL=mongodb://mongodb:27017/app_dev",
	},
	"valkey": {
		service: "valkey",
		ports:   []int{6379},
		image:   "valkey/valkey:",
		block: `  valkey:
    image: valkey/valkey:9
    volumes: ["valkeydata:/data"]
    healthcheck:
      test: ["CMD", "valkey-cli", "ping"]
      interval: 2s
      timeout: 3s
      retries: 15
`,
		volume: "valkeydata",
		note:   "# Valkey in the box, with any Redis client:\n# REDIS_URL=redis://valkey:6379",
	},
	"memcached": {
		service: "memcached",
		ports:   []int{11211},
		image:   "memcached:",
		// Memcached keeps everything in memory, so it has no volume. Its image has no client, so
		// the check speaks the text protocol through bash.
		block: `  memcached:
    image: memcached:1
    healthcheck:
      test: ["CMD", "bash", "-c", "exec 3<>/dev/tcp/127.0.0.1/11211 && printf 'version\\r\\n' >&3 && read -t 2 reply <&3 && [[ $$reply == VERSION* ]]"]
      interval: 2s
      timeout: 3s
      retries: 15
`,
		note: "# Memcached in the box:\n# MEMCACHED_SERVERS=memcached:11211",
	},
	"rabbitmq": {
		service: "rabbitmq",
		ports:   []int{5672, 15672},
		image:   "rabbitmq:",
		// RabbitMQ keeps its data under its node name, which defaults to the container's
		// hostname and so changes when Compose recreates it. A fixed name keeps the queues.
		block: `  rabbitmq:
    image: rabbitmq:4-management
    environment:
      RABBITMQ_NODENAME: rabbit@localhost
      RABBITMQ_DEFAULT_USER: app
      RABBITMQ_DEFAULT_PASS: dev-password
    volumes: ["rabbitmqdata:/var/lib/rabbitmq"]
    healthcheck:
      test: ["CMD", "rabbitmq-diagnostics", "-q", "ping"]
      interval: 5s
      timeout: 10s
      retries: 15
      start_period: 30s
`,
		volume: "rabbitmqdata",
		note:   "# RabbitMQ in the box, with its management API at http://rabbitmq:15672:\n# AMQP_URL=amqp://app:dev-password@rabbitmq:5672",
	},
	"opensearch": {
		service: "opensearch",
		ports:   []int{9200},
		image:   "opensearchproject/opensearch:",
		// One node with the security plugin off: plain HTTP and no admin password, as a local
		// search index needs. The heap is capped so it fits beside the box.
		block: `  opensearch:
    image: opensearchproject/opensearch:3
    environment:
      discovery.type: single-node
      DISABLE_SECURITY_PLUGIN: "true"
      DISABLE_INSTALL_DEMO_CONFIG: "true"
      OPENSEARCH_JAVA_OPTS: -Xms512m -Xmx512m
    volumes: ["opensearchdata:/usr/share/opensearch/data"]
    healthcheck:
      test: ["CMD", "curl", "-fs", "http://localhost:9200/_cluster/health?wait_for_status=yellow&timeout=2s"]
      interval: 5s
      timeout: 5s
      retries: 15
      start_period: 60s
`,
		volume: "opensearchdata",
		note:   "# OpenSearch in the box:\n# OPENSEARCH_URL=http://opensearch:9200",
	},
	"mailpit": {
		service: "mailpit",
		ports:   []int{1025, 8025},
		image:   "axllent/mailpit:",
		block: `  mailpit:
    image: axllent/mailpit:v1
    environment:
      MP_DATABASE: /data/mailpit.db
    volumes: ["mailpitdata:/data"]
    healthcheck:
      test: ["CMD", "/mailpit", "readyz"]
      interval: 2s
      timeout: 3s
      retries: 15
`,
		volume: "mailpitdata",
		note:   "# Mailpit in the box catches all mail; read it at http://mailpit:8025:\n# SMTP_URL=smtp://mailpit:1025",
	},
}

// composeFor renders a .agent/compose.yml holding just the chosen services (in ComposeServices
// order, unknowns ignored). Returns "" when none are chosen.
func composeFor(services []string) string {
	var blocks, vols, notes []string
	for _, name := range ComposeServices {
		if !slices.Contains(services, name) {
			continue
		}
		u := composeCatalog[name]
		blocks = append(blocks, u.block)
		if u.volume != "" {
			vols = append(vols, "  "+u.volume+":")
		}
		if u.note != "" {
			notes = append(notes, u.note)
		}
	}
	if len(blocks) == 0 {
		return ""
	}
	var b strings.Builder
	// Named volumes outlive a stop, so the header says so and names the one command that does
	// delete them: calling this data throwaway invited someone to find out otherwise.
	b.WriteString("# Services for this project. Start with coop up; stop with coop down.\n")
	b.WriteString("# Agents reach each service by its name below.\n")
	b.WriteString("# Data stays in named volumes when services stop.\n")
	b.WriteString("# coop down --delete-volumes deletes those volumes and their data.\n")
	for _, n := range notes {
		b.WriteString("#\n" + n + "\n")
	}
	b.WriteString("services:\n")
	for _, bl := range blocks {
		b.WriteString(bl)
	}
	if len(vols) > 0 {
		b.WriteString("volumes:\n")
		for _, v := range vols {
			b.WriteString(v + "\n")
		}
	}
	return b.String()
}

// WriteCompose scaffolds .agent/compose.yml for the chosen sibling services (a subset of
// ComposeServices), never clobbering an existing file. It is a no-op when no service is chosen
// — coop never adds a db/redis a project didn't ask for. It writes the DEFAULT location
// (project.DefaultCompose); a repo that later moves the file says so via box.compose.
func WriteCompose(repo string, services []string) error {
	content := composeFor(services)
	if content == "" {
		return nil
	}
	dest := filepath.Join(repo, filepath.FromSlash(project.DefaultCompose))
	s := &scaffolder{repo: repo}
	return s.writeContentIfAbsent(dest, content, 0o644)
}
