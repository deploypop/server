package publisher

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/deploypop/server/internal/build"
	"github.com/deploypop/server/internal/platform"
	"github.com/jackc/pgx/v5"
)

type attachment struct {
	Path, Digest string
	Bytes        []byte
}
type snapshot struct {
	Version                   int
	Engine, Directory, Digest string
	Database                  []byte
	Files                     []attachment
}

func checksum(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (j Job) validAttachment() bool {
	return uuid.MatchString(j.ImportID) && slices.Contains([]string{"media", "uploads", "attachments"}, j.Attach)
}
func (j Job) attachmentVolume() string { return "dp-files-" + j.ImportID }
func (j Job) attachmentMount() string {
	return "type=volume,source=" + j.attachmentVolume() + ",target=/app/" + j.Attach + ",volume-nocopy"
}

func (b *snapshot) valid(j Job) bool {
	if b.Version != 1 || len(b.Database) == 0 || len(b.Files) > 5000 || len(b.Digest) != 64 {
		return false
	}
	if b.Directory != "" && !slices.Contains([]string{"media", "uploads", "attachments"}, b.Directory) {
		return false
	}
	if j.SQLite != "" {
		if b.Engine != "sqlite" || !filename.MatchString(j.SQLite) || !bytes.HasPrefix(b.Database, []byte("SQLite format 3\x00")) || checksum(b.Database) != b.Digest {
			return false
		}
	} else if j.Engine == "" || j.Engine != b.Engine {
		return false
	}
	paths := map[string]bool{}
	for _, f := range b.Files {
		name := f.Path
		if !fs.ValidPath(name) || len(name) > 1024 || strings.ContainsAny(name, "\\:\x00") || paths[name] || checksum(f.Bytes) != f.Digest {
			return false
		}
		paths[name] = true
		for part := range strings.SplitSeq(name, "/") {
			if strings.HasPrefix(part, ".") {
				return false
			}
		}
		if b.Directory != "" && strings.HasPrefix(name, b.Directory+"/") {
			continue
		}
		if j.SQLite == "" || !(strings.HasPrefix(name, "data/files/") || strings.HasPrefix(name, "data/attachments/") || strings.HasPrefix(name, "data/uploads/")) {
			return false
		}
	}
	return true
}

func (p *Publisher) beginImport(ctx context.Context, j *Job) (*snapshot, error) {
	dir := p.Swarm.ImportDir
	if !filepath.IsAbs(dir) || j.Generation != 0 || j.Previous != "" || !uuid.MatchString(j.Release) {
		return nil, stale
	}
	file := filepath.Join(dir, j.Release+".import")
	st, err := os.Lstat(file)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > 64<<20 {
		return nil, stale
	}
	raw, err := os.ReadFile(file)
	var b snapshot
	if err != nil || checksum(raw) != j.Migration || !utf8.Valid(raw) || json.Unmarshal(raw, &b) != nil || !b.valid(*j) {
		return nil, stale
	}
	j.Attach = b.Directory
	err = p.Queue.guard(ctx, *j, func(tx pgx.Tx) error {
		// Lease recovery is safe before the first write only.
		if j.ImportID != "" {
			return tx.QueryRow(ctx, `SELECT id::text FROM service_imports WHERE service_id=$1 AND release_id=$2 AND attachment_dir=$3 AND started_at IS NULL`, j.Service, j.Release, j.Attach).Scan(&j.ImportID)
		}
		return tx.QueryRow(ctx, `INSERT INTO service_imports(service_id,release_id,attachment_dir)
 SELECT $1::uuid,$2::uuid,$3 WHERE NOT EXISTS(SELECT FROM service_storage WHERE service_id=$1)
 AND NOT EXISTS(SELECT FROM service_databases WHERE service_id=$1)
 RETURNING id::text`, j.Service, j.Release, j.Attach).Scan(&j.ImportID)
	})
	return &b, err
}

func (p *Publisher) restore(ctx context.Context, j Job, b *snapshot) error {
	s := p.Swarm
	if j.Attach != "" {
		if !j.validAttachment() || s.ensureVolume(ctx, j.attachmentVolume(), j.Service, j.ImportID, false) != nil {
			return stale
		}
		if _, err := s.worker(ctx, "run", "--rm", "--pull=never", "--network=none", "--read-only", "--cap-drop=ALL", "--cap-add=CHOWN", "--security-opt=no-new-privileges", "--user=0:0", "--mount", j.attachmentMount(), "--entrypoint", "chown", build.NodeImage, "1000:1000", "/app/"+j.Attach); err != nil {
			return stale
		}
	}
	mark := func(sql string) error {
		return p.Queue.guard(ctx, j, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, sql, j.Service, j.Release, j.ImportID)
			if err != nil || tag.RowsAffected() != 1 {
				return stale
			}
			return nil
		})
	}
	if mark("UPDATE service_imports SET started_at=now() WHERE service_id=$1 AND release_id=$2 AND id=$3 AND started_at IS NULL") != nil {
		return stale
	}
	if j.Engine != "" {
		if err := s.restoreDB(ctx, j, b); err != nil {
			return err
		}
	}
	if j.SQLite != "" || j.Attach != "" {
		if err := s.restoreFiles(ctx, j, b); err != nil {
			return err
		}
	}
	if mark("UPDATE service_imports SET ready_at=now() WHERE service_id=$1 AND release_id=$2 AND id=$3 AND ready_at IS NULL") != nil {
		return stale
	}
	_ = os.Remove(filepath.Join(s.ImportDir, j.Release+".import"))
	return nil
}

// Fixed helper with no network, no host paths, and access only to fresh
// volumes. The SQLite bootstrap created a blank DB, never replace a user DB.
const writeFiles = `const fs=require('node:fs'), crypto=require('node:crypto'), path=require('node:path')
const {DatabaseSync}=require('node:sqlite')
const files=JSON.parse(fs.readFileSync(0,'utf8')), db=process.argv[1], extra=process.argv[2]
if(extra && fs.readdirSync('/app/'+extra).length) process.exit(2)
if(db){
 const dir='/app/data/', file=dir+db
 if(fs.readdirSync(dir).some(n=>n!==db)) process.exit(3)
 const blank=new DatabaseSync(file,{readOnly:true})
 if(blank.prepare('SELECT count(*) AS n FROM sqlite_schema').get().n)process.exit(4)
 blank.close()
 fs.unlinkSync(file)
}
for(const f of files){
 const dest='/app/'+f.Path
 fs.mkdirSync(path.dirname(dest),{recursive:true})
 fs.writeFileSync(dest,Buffer.from(f.Bytes,'base64'),{flag:'wx',mode:0o600,flush:true})
 if(crypto.createHash('sha256').update(fs.readFileSync(dest)).digest('hex')!==f.Digest)process.exit(5)
}
if(db){
 const checked=new DatabaseSync('/app/data/'+db,{readOnly:true})
 if(checked.prepare('PRAGMA integrity_check').get().integrity_check!=='ok')process.exit(6)
 checked.close()
}`

func (s Swarm) restoreFiles(ctx context.Context, j Job, b *snapshot) error {
	args := []string{}
	files := b.Files
	if j.SQLite != "" {
		args = append(args, "--mount", j.mount())
		files = append(files, attachment{"data/" + j.SQLite, b.Digest, b.Database})
	}
	if j.Attach != "" {
		args = append(args, "--mount", j.attachmentMount())
	}
	payload, err := json.Marshal(files)
	if err != nil {
		return stale
	}
	_, err = s.helper(ctx, "none", bytes.NewReader(payload), append(args, "--entrypoint", "node", build.NodeImage, "-e", writeFiles, j.SQLite, j.Attach)...)
	return err
}

func (s Swarm) helper(ctx context.Context, network string, input io.Reader, args ...string) ([]byte, error) {
	if _, ok := ctx.Value(guardKey{}).(platform.FencedDB); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
	}
	var flags []string
	if s.WorkerContext != "" {
		flags = append(flags, "--context", s.WorkerContext)
	}
	flags = append(flags, "run", "--rm", "-i", "--pull=never", "--network", network, "--user=1000:1000", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--memory=768m", "--pids-limit=64", "--log-driver=none")
	unlock, lockErr := commandLock(ctx)
	if lockErr != nil {
		return nil, lockErr
	}
	defer unlock()
	cmd := exec.CommandContext(ctx, "docker", append(flags, args...)...)
	cmd.Stdin = input
	stdout, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return nil, stale
	}
	out, err := io.ReadAll(io.LimitReader(stdout, (48<<20)+1))
	stdout.Close()
	if cmd.Wait() != nil || err != nil || len(out) > 48<<20 {
		return nil, stale
	}
	return out, nil
}

// SQL and native archive parsing run outside the database container. Only
// the app login crosses stdin, never admin credentials, argv or inspect.
const pgLoad = `IFS= read -r PGPASSWORD
export PGPASSWORD PGTZ=UTC PGCLIENTENCODING=UTF8
exec pg_restore -w --exit-on-error --single-transaction --no-owner --no-privileges --no-tablespaces -h "$1" -U appuser -d appdb`
const pgCheck = `IFS= read -r PGPASSWORD
export PGPASSWORD PGTZ=UTC PGCLIENTENCODING=UTF8
exec pg_dump -w --data-only --no-owner --no-privileges -h "$1" -U appuser -d appdb`
const mysqlLoad = `IFS= read -r MYSQL_PWD
export MYSQL_PWD
exec mysql --no-defaults --binary-mode=1 --local-infile=0 --default-character-set=utf8mb4 -h "$1" -uappuser appdb`
const mysqlCheck = `IFS= read -r MYSQL_PWD
export MYSQL_PWD
exec mysqldump --no-defaults --single-transaction --quick --hex-blob --skip-extended-insert --complete-insert --skip-comments --skip-lock-tables --skip-add-locks --set-gtid-purged=OFF --no-tablespaces --skip-triggers --default-character-set=utf8mb4 -h "$1" -uappuser appdb`

func (s Swarm) restoreDB(ctx context.Context, j Job, b *snapshot) error {
	if !j.dbValid() || !privateIPv4(j.DBHost) || !dockerID.MatchString(j.Instance) || !dockerID.MatchString(j.Network) {
		return stale
	}
	id, err := s.worker(ctx, "ps", "--filter", "label=com.docker.swarm.service.id="+j.Instance, "-q", "--no-trunc")
	if err != nil || !regexp.MustCompile("^[a-f0-9]{64}$").MatchString(id) {
		return stale
	}
	secret, err := s.worker(ctx, "exec", id, "cat", "/run/secrets/db_pass")
	if err != nil || !regexp.MustCompile("^[a-f0-9]{48}$").MatchString(secret) {
		return stale
	}
	load, check := mysqlLoad, mysqlCheck
	pg := j.Engine == "postgresql"
	if pg {
		load, check = pgLoad, pgCheck
	}
	run := func(script string, data []byte) ([]byte, error) {
		return s.helper(ctx, j.Network, io.MultiReader(strings.NewReader(secret+"\n"), bytes.NewReader(data)), "--entrypoint", "sh", j.dbConfig().image, "-ec", script, "restore", j.DBHost)
	}
	if _, err = run(load, b.Database); err != nil {
		return stale
	}
	rows, err := run(check, nil)
	if err != nil || rowsDigest(rows, pg) != b.Digest {
		return stale
	}
	return nil
}

func rowsDigest(rows []byte, pg bool) string {
	var hashes []string
	var table string
	for line := range strings.SplitSeq(string(rows), "\n") {
		switch {
		case table != "":
			if line == `\.` {
				table = ""
				continue
			}
			hashes = append(hashes, checksum([]byte(table+"\x00"+line)))
		case pg && strings.HasPrefix(line, "COPY ") && strings.HasSuffix(line, " FROM stdin;"):
			table = line
			hashes = append(hashes, checksum([]byte(line)))
		case pg && strings.HasPrefix(line, "SELECT pg_catalog.setval(") || !pg && (strings.HasPrefix(line, "INSERT INTO ") || strings.HasPrefix(line, "CREATE TABLE ")):
			hashes = append(hashes, checksum([]byte(line)))
		}
	}
	if table != "" || len(hashes) == 0 {
		return ""
	}
	slices.Sort(hashes)
	return checksum([]byte(strings.Join(hashes, "")))
}
