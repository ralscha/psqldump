package dump

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"psqldump/internal/artifact"
	"psqldump/internal/fileutil"
	"psqldump/internal/postgres"
)

const pgClientImage = "postgres:alpine"

type Config struct {
	Host      string
	Port      int
	User      string
	Password  string
	DBName    string
	OutDir    string
	PgVersion string
}

func ServerVersion(cfg Config) (string, error) {
	return ServerVersionContext(context.Background(), cfg)
}

func ServerVersionContext(ctx context.Context, cfg Config) (string, error) {
	if err := validateConnectionConfig(cfg); err != nil {
		return "", err
	}

	args := []string{
		"run", "--rm",
		"-e", "PGPASSWORD",
		pgClientImage,
		"psql",
		"-h", cfg.Host,
		"-p", fmt.Sprintf("%d", cfg.Port),
		"-U", cfg.User,
		"-d", cfg.DBName,
		"-t", "-A",
		"-c", "SELECT current_setting('server_version_num')",
	}

	// #nosec G204 -- args are built from config values; this is a Docker CLI wrapper
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = environmentWithPassword(cfg.Password)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("docker psql version query failed: %w", err)
	}

	raw := strings.TrimSpace(out.String())
	if raw == "" {
		return "", fmt.Errorf("empty version response from server")
	}

	major, err := postgres.VersionFromServerNumber(raw)
	if err != nil {
		return "", err
	}

	fmt.Printf("Detected PostgreSQL server version: %s (raw: %s)\n", major, raw)
	return major, nil
}

func Run(cfg Config) (string, error) {
	return RunContext(context.Background(), cfg)
}

func RunContext(ctx context.Context, cfg Config) (string, error) {
	if err := validateConnectionConfig(cfg); err != nil {
		return "", err
	}
	if cfg.OutDir == "" {
		cfg.OutDir = "."
	}
	if err := os.MkdirAll(cfg.OutDir, 0o750); err != nil {
		return "", fmt.Errorf("create output dir: %w", err)
	}

	pgVer := cfg.PgVersion
	if pgVer == "" {
		v, err := ServerVersionContext(ctx, cfg)
		if err != nil {
			return "", fmt.Errorf("auto-detect pg version for dump: %w", err)
		}
		pgVer = v
	}
	if err := postgres.ValidateVersion(pgVer); err != nil {
		return "", err
	}

	clientImage := fmt.Sprintf("postgres:%s-alpine", pgVer)

	dumpFileName := artifact.DumpFileName(cfg.DBName)
	dumpPath := filepath.Join(cfg.OutDir, dumpFileName)

	args := []string{
		"run", "--rm",
		"-e", "PGPASSWORD",
		clientImage,
		"pg_dump",
		"-h", cfg.Host,
		"-p", fmt.Sprintf("%d", cfg.Port),
		"-U", cfg.User,
		"-d", cfg.DBName,
		"--no-owner",
		"--no-acl",
	}

	fmt.Printf("Dumping %s@%s:%d/%s -> %s (via %s)\n", cfg.User, cfg.Host, cfg.Port, cfg.DBName, dumpPath, clientImage)

	// Keep the catalog reader open so pg_dump sees precisely the same snapshot.
	snapshot, finish, err := openSnapshot(ctx, cfg, clientImage)
	if err != nil {
		return "", err
	}
	defer finish()
	args = append(args, "--snapshot", snapshot.ID)
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = environmentWithPassword(cfg.Password)
	cmd.Stderr = os.Stderr
	if err := fileutil.WriteAtomic(dumpPath, 0o600, func(output io.Writer) error {
		manifest, err := json.Marshal(snapshot.Schemas)
		if err != nil {
			return err
		}
		if _, err = fmt.Fprintf(output, "-- Archived schemas (JSON): %s\n", manifest); err != nil {
			return err
		}
		cmd.Stdout = output
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("docker pg_dump failed: %w", err)
		}
		return nil
	}); err != nil {
		return "", fmt.Errorf("write dump file: %w", err)
	}

	fmt.Printf("Dump complete: %s (%d bytes)\n", dumpPath, fileSize(dumpPath))
	return dumpPath, nil
}

type snapshotInfo struct {
	ID      string   `json:"snapshot"`
	Schemas []string `json:"schemas"`
}

// openSnapshot keeps psql's read-only transaction alive until pg_dump exits.
func openSnapshot(ctx context.Context, cfg Config, image string) (snapshotInfo, func(), error) {
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "-i", "-e", "PGPASSWORD", image, "psql", "-X", "-qAt", "-v", "ON_ERROR_STOP=1", "-h", cfg.Host, "-p", fmt.Sprint(cfg.Port), "-U", cfg.User, "-d", cfg.DBName)
	cmd.Env = environmentWithPassword(cfg.Password)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return snapshotInfo{}, nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return snapshotInfo{}, nil, err
	}
	if err = cmd.Start(); err != nil {
		stdin.Close()
		return snapshotInfo{}, nil, err
	}
	finish := func() { stdin.Close(); _ = cmd.Wait() }
	const query = `BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY;
SELECT json_build_object('snapshot',pg_export_snapshot(),'schemas',COALESCE(json_agg(nspname ORDER BY nspname),'[]'::json)) FROM pg_catalog.pg_namespace WHERE left(nspname,3) <> 'pg_' AND nspname <> 'information_schema';
`
	if _, err = io.WriteString(stdin, query); err != nil {
		finish()
		return snapshotInfo{}, nil, err
	}
	line, err := bufio.NewReader(stdout).ReadBytes('\n')
	if err != nil {
		finish()
		return snapshotInfo{}, nil, fmt.Errorf("read database snapshot: %w", err)
	}
	var metadata snapshotInfo
	if err := json.Unmarshal(line, &metadata); err != nil {
		finish()
		return metadata, nil, fmt.Errorf("decode database snapshot: %w", err)
	}
	if metadata.ID == "" {
		finish()
		return metadata, nil, fmt.Errorf("server returned an empty snapshot ID")
	}
	return metadata, finish, nil
}

func validateConnectionConfig(cfg Config) error {
	if cfg.Host == "" {
		return fmt.Errorf("PostgreSQL host is required")
	}
	if cfg.Port <= 0 || cfg.Port > 65535 {
		return fmt.Errorf("invalid PostgreSQL port: %d", cfg.Port)
	}
	if cfg.User == "" {
		return fmt.Errorf("PostgreSQL user is required")
	}
	if cfg.DBName == "" {
		return fmt.Errorf("database name is required")
	}
	for name, value := range map[string]string{
		"host": cfg.Host, "user": cfg.User, "database name": cfg.DBName,
	} {
		if strings.ContainsRune(value, '\x00') {
			return fmt.Errorf("%s cannot contain a null byte", name)
		}
	}
	return nil
}

func environmentWithPassword(password string) []string {
	environment := os.Environ()
	result := make([]string, 0, len(environment)+1)
	for _, entry := range environment {
		name, _, found := strings.Cut(entry, "=")
		if found && strings.EqualFold(name, "PGPASSWORD") {
			continue
		}
		result = append(result, entry)
	}
	return append(result, "PGPASSWORD="+password)
}

func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}
