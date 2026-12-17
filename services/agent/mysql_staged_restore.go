package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// MySQL DDL is not transactional, so replaying a dump straight into the target
// can leave it half-restored. A staged restore instead:
//
//  1. replays the dump into a fresh staging database (clouddeck_restore_<id>),
//  2. validates the staged tables,
//  3. activates them with one atomic RENAME TABLE that also moves the current
//     target tables into clouddeck_restore_<id>_pre (the pre-restore recovery
//     point).
//
// A failure or interruption before step 3 leaves the target untouched and drops
// the staging database. Step 3 is atomic in MySQL 8.0+ (InnoDB atomic DDL).
// Dumps containing views, routines, events or triggers are refused because
// RENAME TABLE cannot move those objects between databases.

const mysqlStagingPrefix = "clouddeck_restore_"

var mysqlStagingName = regexp.MustCompile(`^clouddeck_restore_[a-f0-9]{12}(_pre)?$`)

var errMySQLUnsupportedObjects = errors.New("MySQL backup contains views, routines, events or triggers, which staged restore cannot activate atomically; restore it manually from a snapshot")

type mysqlClient struct {
	binary       string
	defaultsPath string
	config       *databaseBackupConfig
}

func quoteMySQLIdentifier(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

func (c mysqlClient) args(database string) []string {
	sslArg := "--ssl-mode=REQUIRED"
	if c.config.SSLMode == "disable" {
		sslArg = "--ssl-mode=DISABLED"
	}
	args := []string{
		"--defaults-extra-file=" + c.defaultsPath,
		"--host=" + c.config.Host,
		"--port=" + strconv.Itoa(c.config.Port),
		"--user=" + c.config.Username,
		sslArg,
		"--batch", "--skip-column-names", "--unbuffered",
	}
	if database != "" {
		args = append(args, "--database="+database)
	}
	return args
}

// run executes SQL from input in its own connection. The first statement
// reports the connection ID; if ctx ends, the server-side connection is killed
// as well as the client, so an interrupted statement cannot finish later.
func (c mysqlClient) run(ctx context.Context, database string, input io.Reader, output io.Writer) error {
	command := exec.Command(c.binary, c.args(database)...)
	command.Env = commandEnvironment()
	command.Stdin = io.MultiReader(strings.NewReader("SELECT CONNECTION_ID();\n"), input)
	command.Stderr = io.Discard
	stdout, err := command.StdoutPipe()
	if err != nil {
		return errors.New("unable to prepare MySQL client")
	}
	if err := command.Start(); err != nil {
		return errors.New("unable to start MySQL client")
	}
	reader := bufio.NewReader(stdout)
	idLine := make(chan string, 1)
	copied := make(chan error, 1)
	go func() {
		line, err := reader.ReadString('\n')
		idLine <- strings.TrimSpace(line)
		if err != nil {
			copied <- nil
			return
		}
		if output == nil {
			output = io.Discard
		}
		_, err = io.Copy(output, reader)
		copied <- err
	}()
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()

	connectionID := ""
	select {
	case connectionID = <-idLine:
	case <-ctx.Done():
	}
	select {
	case err := <-done:
		<-copied
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return errors.New("MySQL statement failed")
		}
		return nil
	case <-ctx.Done():
		if id, parseErr := strconv.ParseUint(connectionID, 10, 64); parseErr == nil {
			killCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = c.run(killCtx, "", strings.NewReader("KILL "+strconv.FormatUint(id, 10)+";\n"), nil)
			cancel()
		}
		_ = command.Process.Kill()
		<-done
		<-copied
		return ctx.Err()
	}
}

func (c mysqlClient) query(ctx context.Context, database, sql string) ([][]string, error) {
	var out bytes.Buffer
	if err := c.run(ctx, database, strings.NewReader(sql+"\n"), &out); err != nil {
		return nil, err
	}
	var rows [][]string
	for _, line := range strings.Split(strings.TrimRight(out.String(), "\n"), "\n") {
		if line != "" {
			rows = append(rows, strings.Split(line, "\t"))
		}
	}
	return rows, nil
}

func sqlStringLiteral(value string) string {
	return "'" + strings.ReplaceAll(strings.ReplaceAll(value, `\`, `\\`), "'", `\'`) + "'"
}

// mysqlDumpFilter streams a mysqldump file into the staging database. It drops
// the dump's own CREATE DATABASE/USE statements (so nothing can reach the
// target), refuses objects staged restore cannot activate, and counts tables.
type mysqlDumpFilter struct {
	expectedDatabase string
	tables           int
}

func (f *mysqlDumpFilter) copy(dst io.Writer, src io.Reader) error {
	reader := bufio.NewReaderSize(src, 1<<20)
	expectedUse := "USE " + quoteMySQLIdentifier(f.expectedDatabase) + ";"
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := strings.TrimSpace(string(line[:min(len(line), 256)]))
			switch {
			case strings.HasPrefix(trimmed, "CREATE DATABASE "):
				line = nil
			case strings.HasPrefix(trimmed, "USE "):
				if trimmed != expectedUse {
					return errors.New("MySQL backup selects an unexpected database")
				}
				line = nil
			case strings.HasPrefix(trimmed, "DELIMITER"), strings.HasPrefix(trimmed, "/*!50001 "),
				strings.HasPrefix(trimmed, "/*!50003 CREATE"), strings.HasPrefix(trimmed, "/*!50106 CREATE"),
				strings.HasPrefix(trimmed, "/*!50003 DROP"), strings.HasPrefix(trimmed, "CREATE DEFINER"),
				strings.HasPrefix(strings.ToUpper(trimmed), "ALTER DATABASE"):
				return errMySQLUnsupportedObjects
			case strings.HasPrefix(trimmed, "CREATE TABLE "):
				f.tables++
			}
			if line != nil {
				if _, writeErr := dst.Write(line); writeErr != nil {
					return writeErr
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func newMySQLStagingName() (string, error) {
	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return mysqlStagingPrefix + hex.EncodeToString(raw), nil
}

func listIn(values []string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = sqlStringLiteral(value)
	}
	return strings.Join(quoted, ",")
}

// stagedMySQLRestore restores dumpPath into target and returns the name of the
// pre-restore database holding the replaced tables ("" if none were replaced).
func stagedMySQLRestore(ctx context.Context, client mysqlClient, target, dumpPath string) (string, error) {
	staging, err := newMySQLStagingName()
	if err != nil {
		return "", errors.New("unable to name MySQL staging database")
	}
	pre := staging + "_pre"
	stagingQuoted, preQuoted, targetQuoted := quoteMySQLIdentifier(staging), quoteMySQLIdentifier(pre), quoteMySQLIdentifier(target)

	// Authenticate first so wrong credentials are not misreported as missing privileges.
	if _, err := client.query(ctx, "", "SELECT 1;"); err != nil {
		if ctx.Err() != nil {
			return "", errors.New("MySQL restore timed out or was cancelled")
		}
		return "", errors.New("MySQL restore command failed")
	}
	if _, err := client.query(ctx, "", "CREATE DATABASE "+stagingQuoted+";"); err != nil {
		if ctx.Err() != nil {
			return "", errors.New("MySQL restore timed out or was cancelled")
		}
		return "", errors.New("unable to create MySQL staging database; grant CREATE and DROP on `clouddeck\\_restore\\_%`")
	}
	activated := false
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = client.query(cleanupCtx, "", "DROP DATABASE IF EXISTS "+stagingQuoted+";")
		if !activated {
			_, _ = client.query(cleanupCtx, "", "DROP DATABASE IF EXISTS "+preQuoted+";")
		}
	}()
	fail := func(err error, message string) (string, error) {
		if ctx.Err() != nil {
			return "", errors.New("MySQL restore timed out or was cancelled; the target database was not changed")
		}
		if errors.Is(err, errMySQLUnsupportedObjects) {
			return "", err
		}
		return "", errors.New(message + "; the target database was not changed")
	}

	// 1. Replay into staging.
	dump, err := os.Open(dumpPath)
	if err != nil {
		return "", errors.New("unable to open MySQL restore dump")
	}
	defer dump.Close()
	filter := &mysqlDumpFilter{expectedDatabase: target}
	pipeReader, pipeWriter := io.Pipe()
	filterErr := make(chan error, 1)
	go func() {
		err := filter.copy(pipeWriter, dump)
		filterErr <- err
		_ = pipeWriter.CloseWithError(err)
	}()
	replayErr := client.run(ctx, staging, pipeReader, nil)
	_ = pipeReader.Close()
	if err := <-filterErr; err != nil && !errors.Is(err, io.ErrClosedPipe) {
		return fail(err, "MySQL backup dump was rejected")
	}
	if replayErr != nil {
		return fail(replayErr, "MySQL restore command failed")
	}

	// 2. Validate the staged database.
	tables, err := client.query(ctx, "", "SELECT table_name FROM information_schema.tables WHERE table_schema="+sqlStringLiteral(staging)+" AND table_type='BASE TABLE' ORDER BY table_name;")
	if err != nil {
		return fail(err, "unable to inspect MySQL staging database")
	}
	if len(tables) == 0 || len(tables) != filter.tables {
		return fail(nil, fmt.Sprintf("MySQL staging database has %d tables but the dump defines %d", len(tables), filter.tables))
	}
	objects, err := client.query(ctx, "", "SELECT (SELECT COUNT(*) FROM information_schema.views WHERE table_schema="+sqlStringLiteral(staging)+")+(SELECT COUNT(*) FROM information_schema.routines WHERE routine_schema="+sqlStringLiteral(staging)+")+(SELECT COUNT(*) FROM information_schema.events WHERE event_schema="+sqlStringLiteral(staging)+")+(SELECT COUNT(*) FROM information_schema.triggers WHERE trigger_schema="+sqlStringLiteral(staging)+");")
	if err != nil || len(objects) != 1 || objects[0][0] != "0" {
		return fail(errMySQLUnsupportedObjects, "")
	}
	names := make([]string, len(tables))
	for i, row := range tables {
		names[i] = row[0]
	}
	existing, err := client.query(ctx, "", "SELECT table_name FROM information_schema.tables WHERE table_schema="+sqlStringLiteral(target)+" AND table_name IN ("+listIn(names)+");")
	if err != nil {
		return fail(err, "unable to inspect MySQL target database")
	}
	if len(existing) > 0 {
		replaced := make([]string, len(existing))
		for i, row := range existing {
			replaced[i] = row[0]
		}
		triggers, err := client.query(ctx, "", "SELECT COUNT(*) FROM information_schema.triggers WHERE event_object_schema="+sqlStringLiteral(target)+" AND event_object_table IN ("+listIn(replaced)+");")
		if err != nil || len(triggers) != 1 || triggers[0][0] != "0" {
			return fail(nil, "MySQL target tables have triggers, which staged restore cannot move")
		}
	}

	// 3. Activate atomically: current tables to the recovery point, staged tables to the target.
	if _, err := client.query(ctx, "", "CREATE DATABASE "+preQuoted+";"); err != nil {
		return fail(err, "unable to create MySQL pre-restore database")
	}
	isExisting := map[string]bool{}
	for _, row := range existing {
		isExisting[row[0]] = true
	}
	var pairs []string
	for _, name := range names {
		table := quoteMySQLIdentifier(name)
		if isExisting[name] {
			pairs = append(pairs, targetQuoted+"."+table+" TO "+preQuoted+"."+table)
		}
		pairs = append(pairs, stagingQuoted+"."+table+" TO "+targetQuoted+"."+table)
	}
	if _, err := client.query(ctx, "", "SET SESSION foreign_key_checks=0; RENAME TABLE "+strings.Join(pairs, ", ")+";"); err != nil {
		return fail(err, "MySQL restore activation failed")
	}
	activated = true
	if len(existing) == 0 {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_, _ = client.query(cleanupCtx, "", "DROP DATABASE IF EXISTS "+preQuoted+";")
		cancel()
		return "", nil
	}
	return pre, nil
}
