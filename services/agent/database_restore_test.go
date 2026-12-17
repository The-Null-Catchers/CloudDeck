package main

import (
 "archive/tar"
 "compress/gzip"
 "context"
 "crypto/sha256"
 "encoding/hex"
 "io"
 "os"
 "path/filepath"
 "strings"
 "testing"
)

func writeRestoreArchive(t *testing.T,root,id,kind string)(string,string){
 t.Helper()
 key:=id+".tar.gz"
 path:=filepath.Join(root,key)
 file,err:=os.OpenFile(path,os.O_WRONLY|os.O_CREATE|os.O_EXCL,0600);if err!=nil{t.Fatal(err)}
 hash:=sha256.New();gz:=gzip.NewWriter(io.MultiWriter(file,hash));tw:=tar.NewWriter(gz)
 if err:=tw.WriteHeader(&tar.Header{Name:"dump/",Mode:0700,Typeflag:tar.TypeDir});err!=nil{t.Fatal(err)}
 name:="dump/database.dump";body:=[]byte("PGDMP-restore-content")
 if kind=="mysql"{name="dump/database.sql";body=[]byte("CREATE TABLE restored (id INT);")}
 if err:=tw.WriteHeader(&tar.Header{Name:name,Mode:0600,Typeflag:tar.TypeReg,Size:int64(len(body))});err!=nil{t.Fatal(err)}
 if _,err:=tw.Write(body);err!=nil{t.Fatal(err)}
 if err:=tw.Close();err!=nil{t.Fatal(err)};if err:=gz.Close();err!=nil{t.Fatal(err)};if err:=file.Sync();err!=nil{t.Fatal(err)};if err:=file.Close();err!=nil{t.Fatal(err)}
 return key,hex.EncodeToString(hash.Sum(nil))
}

func TestPostgresRestoreUsesCredentialFileAndFixedTooling(t *testing.T){
 root:=t.TempDir();t.Setenv("CLOUDDECK_BACKUP_DIR",root)
 id:="aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee";key,sha:=writeRestoreArchive(t,root,id,"postgres")
 tools:=t.TempDir();marker:=filepath.Join(tools,"restored");script:=filepath.Join(tools,"pg_restore")
 body:="#!/bin/sh\ncase \"$*\" in *super-secret*) exit 41;; esac\n[ -f \"$PGPASSFILE\" ] || exit 42\ngrep -q 'super-secret' \"$PGPASSFILE\" || exit 43\ncase \"$*\" in *--clean*--if-exists*--exit-on-error*) ;; *) exit 44;; esac\ntouch '"+marker+"'\n"
 if err:=os.WriteFile(script,[]byte(body),0700);err!=nil{t.Fatal(err)};t.Setenv("CLOUDDECK_PG_RESTORE_BIN",script)
 err:=restoreDatabase(context.Background(),databaseRestorePayload{BackupID:id,Kind:"postgres",DatabaseName:"appdb",TargetType:"local",StorageKey:key,ExpectedSHA256:sha,Database:&databaseBackupConfig{Host:"db.internal",Port:5432,Username:"backup",Password:"super-secret",SSLMode:"require"}})
 if err!=nil{t.Fatal(err)};if _,err:=os.Stat(marker);err!=nil{t.Fatalf("restore tool did not run: %v",err)}
}

func TestMysqlStagedRestoreKeepsPasswordOutOfArgumentsAndFailsClosed(t *testing.T){
 root:=t.TempDir();t.Setenv("CLOUDDECK_BACKUP_DIR",root)
 id:="11111111-2222-4333-8444-555555555555";key,sha:=writeRestoreArchive(t,root,id,"mysql")
 tools:=t.TempDir();calls:=filepath.Join(tools,"calls");script:=filepath.Join(tools,"mysql")
 // Each invocation must take the password from the defaults file only. The
 // fake authenticates, then fails as if CREATE DATABASE was denied.
 body:="#!/bin/sh\ncase \"$*\" in *super-secret*) exit 41;; esac\ncase \"$1\" in --defaults-extra-file=*) credentials=\"${1#*=}\";; *) exit 42;; esac\ngrep -q 'super-secret' \"$credentials\" || exit 43\necho \"$*\" >> '"+calls+"'\ninput=$(cat)\necho 7\ncase \"$input\" in *'CREATE DATABASE'*) exit 1;; esac\necho 1\n"
 if err:=os.WriteFile(script,[]byte(body),0700);err!=nil{t.Fatal(err)};t.Setenv("CLOUDDECK_MYSQL_BIN",script)
 err:=restoreDatabase(context.Background(),databaseRestorePayload{BackupID:id,Kind:"mysql",DatabaseName:"appdb",TargetType:"local",StorageKey:key,ExpectedSHA256:sha,Database:&databaseBackupConfig{Host:"db.internal",Port:3306,Username:"backup",Password:"super-secret",SSLMode:"require"}})
 if err==nil||!strings.Contains(err.Error(),"staging database"){t.Fatalf("expected staging creation failure, got %v",err)}
 logged,readErr:=os.ReadFile(calls);if readErr!=nil{t.Fatalf("restore tool did not run: %v",readErr)}
 if strings.Contains(string(logged),"--database=appdb"){t.Fatal("restore touched the target database before staging existed")}
 entries,_:=os.ReadDir(root);for _,entry:=range entries{if entry.Name()!=key{t.Fatalf("restore left %s behind",entry.Name())}}
}

func TestMysqlDumpFilterIsolatesTheTargetAndRefusesUnsupportedObjects(t *testing.T){
 header:="-- MySQL dump\nCREATE DATABASE /*!32312 IF NOT EXISTS*/ `appdb` /*!40100 DEFAULT CHARACTER SET utf8mb4 */;\n\nUSE `appdb`;\n"
 tables:="DROP TABLE IF EXISTS `a`;\nCREATE TABLE `a` (`id` int);\nINSERT INTO `a` VALUES (1,'ALTER DATABASE text in data');\nCREATE TABLE `b` (`id` int);\n"
 filter:=&mysqlDumpFilter{expectedDatabase:"appdb"}
 var out strings.Builder
 if err:=filter.copy(&out,strings.NewReader(header+tables));err!=nil{t.Fatal(err)}
 if strings.Contains(out.String(),"USE `")||strings.Contains(out.String(),"CREATE DATABASE"){t.Fatalf("database selection reached the staging replay: %q",out.String())}
 if filter.tables!=2||!strings.Contains(out.String(),"ALTER DATABASE text in data"){t.Fatalf("tables=%d output=%q",filter.tables,out.String())}
 for name,dump:=range map[string]string{
  "foreign database":"USE `otherdb`;\n",
  "routine delimiter":"DELIMITER ;;\n",
  "view":"/*!50001 CREATE VIEW `v` AS SELECT 1 */;\n",
  "trigger":"/*!50003 CREATE*/ /*!50017 DEFINER=`u`@`%`*/ /*!50003 TRIGGER `t` BEFORE INSERT ON `a` FOR EACH ROW SET @x=1 */;;\n",
  "event":"/*!50106 CREATE*/ /*!50117 DEFINER=`u`@`%`*/ /*!50106 EVENT `e` ON SCHEDULE EVERY 1 DAY DO SELECT 1 */ ;;\n",
  "alter database":"ALTER DATABASE `appdb` CHARACTER SET latin1 ;\n",
 }{
  filter:=&mysqlDumpFilter{expectedDatabase:"appdb"}
  var sink strings.Builder
  if err:=filter.copy(&sink,strings.NewReader(header+dump));err==nil{t.Fatalf("%s was accepted",name)}
  if strings.Contains(sink.String(),strings.TrimSpace(dump)){t.Fatalf("%s reached the replay before refusal",name)}
 }
}

func TestDatabaseRestoreRejectsChecksumMismatchAndUnsafeStorageKey(t *testing.T){
 root:=t.TempDir();t.Setenv("CLOUDDECK_BACKUP_DIR",root)
 id:="66666666-7777-4888-8999-aaaaaaaaaaaa";key,_:=writeRestoreArchive(t,root,id,"postgres")
 config:=&databaseBackupConfig{Host:"db.internal",Port:5432,Username:"backup",Password:"secret",SSLMode:"require"}
 payload:=databaseRestorePayload{BackupID:id,Kind:"postgres",DatabaseName:"appdb",TargetType:"local",StorageKey:key,ExpectedSHA256:strings.Repeat("0",64),Database:config}
 if err:=restoreDatabase(context.Background(),payload);err==nil||!strings.Contains(err.Error(),"checksum"){t.Fatalf("expected checksum rejection, got %v",err)}
 payload.StorageKey="../"+key;if _,_,err:=restoreArchivePath(context.Background(),payload);err==nil{t.Fatal("expected path-shaped storage key to be rejected")}
}
