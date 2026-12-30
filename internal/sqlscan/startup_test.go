package sqlscan

import "testing"

// tags: sql_scan
// TestClientStartup replays what common clients send before their first query.
func TestClientStartup(t *testing.T) {
	names := Setting{"names", "NAMES utf8mb4 COLLATE utf8mb4_unicode_ci"}
	mode := "ONLY_FULL_GROUP_BY,STRICT_TRANS_TABLES,NO_ZERO_IN_DATE,NO_ZERO_DATE,ERROR_FOR_DIVISION_BY_ZERO,NO_ENGINE_SUBSTITUTION"
	read := Statement{Kind: KindRead}
	checkBoth(t, []scanCase{
		// Laravel
		{"use `laravel`;", Statement{Kind: KindUse, Database: "laravel"}},
		{"set names 'utf8mb4' collate 'utf8mb4_unicode_ci'", replay(names)},
		{"set session sql_mode='" + mode + "'", replay(Setting{"sql_mode", "SESSION sql_mode='" + mode + "'"})},
		{"SET SESSION TRANSACTION ISOLATION LEVEL READ COMMITTED", replay(
			Setting{"transaction_isolation", "SESSION TRANSACTION ISOLATION LEVEL READ COMMITTED"})},
		{"set names 'utf8mb4' collate 'utf8mb4_unicode_ci', SESSION sql_mode='A,B', SESSION time_zone='+06:00'", replay(names,
			Setting{"sql_mode", "SESSION sql_mode='A,B'"}, Setting{"time_zone", "SESSION time_zone='+06:00'"})},
		{"select * from `users` where `email` = 'a@b.com' limit 1", read},

		// WordPress
		{"SET NAMES utf8mb4 COLLATE utf8mb4_unicode_520_ci", replay(Setting{"names", "NAMES utf8mb4 COLLATE utf8mb4_unicode_520_ci"})},
		{"SELECT @@SESSION.sql_mode", read},
		{"SET SESSION sql_mode='NO_ENGINE_SUBSTITUTION'", replay(Setting{"sql_mode", "SESSION sql_mode='NO_ENGINE_SUBSTITUTION'"})},
		{"SELECT SQL_CALC_FOUND_ROWS  wp_posts.ID\n\t\t\t\t\tFROM wp_posts  WHERE 1=1  LIMIT 0, 10", Statement{Kind: KindRead, CalcFoundRows: true}},
		{"SELECT FOUND_ROWS()", Statement{Kind: KindRead, ReadsFoundRows: true}},
		{"SHOW FULL COLUMNS FROM `wp_options`", read},

		// PDO, mysqlclient, PyMySQL, SQLAlchemy, Django
		{"SET AUTOCOMMIT = 0", replay(Setting{"autocommit", "autocommit=0"})},
		{"SET autocommit=1", replay(Setting{"autocommit", "autocommit=1"})},
		{"SET SQL_AUTO_IS_NULL = 0", replay(Setting{"sql_auto_is_null", "SESSION sql_auto_is_null=0"})},
		{"SELECT @@version, @@version_comment, @@sql_mode, @@default_storage_engine", read},
		{"ROLLBACK", Statement{Kind: KindRollback}},

		// Connector/J
		{"/* mysql-connector-java-8.0.33 (Revision: 7d6b0800528b6b25c68b52dc10d6c1c8429c100c) */SELECT  @@session.auto_increment_increment AS auto_increment_increment, " +
			"@@character_set_client AS character_set_client, @@session.transaction_isolation AS transaction_isolation, @@wait_timeout AS wait_timeout", read},
		{"SET character_set_results = NULL", replay(Setting{"character_set_results", "SESSION character_set_results=NULL"})},
		{"SET sql_mode='STRICT_TRANS_TABLES'", replay(Setting{"sql_mode", "SESSION sql_mode='STRICT_TRANS_TABLES'"})},
		{"SET SESSION TRANSACTION READ WRITE", replay(Setting{"transaction_read_only", "SESSION TRANSACTION READ WRITE"})},

		// node mysql2, Go, Rails
		{"SELECT CONNECTION_ID()", Statement{Kind: KindRead, ReadsConnectionID: true}},
		{"SET time_zone='+00:00'", replay(Setting{"time_zone", "SESSION time_zone='+00:00'"})},
		{"SET  @@SESSION.sql_mode = CONCAT(@@sql_mode, ',STRICT_ALL_TABLES'),  @@SESSION.wait_timeout = 2147483",
			Statement{Kind: KindSet, Pin: PinSessionSetting}},
	})
}

// tags: sql_scan
// TestDumpFiles covers statements written by mysqldump and mariadb-dump.
func TestDumpFiles(t *testing.T) {
	variable := Statement{Kind: KindSet, Pin: PinUserVariable}
	ddl := Statement{Kind: KindDDL}
	checkBoth(t, []scanCase{
		{"/*!40101 SET @OLD_CHARACTER_SET_CLIENT=@@CHARACTER_SET_CLIENT */", variable},
		{"/*!40101 SET NAMES utf8 */", replay(Setting{"names", "NAMES utf8"})},
		{"/*!50503 SET NAMES utf8mb4 */", replay(Setting{"names", "NAMES utf8mb4"})},
		{"/*!40103 SET TIME_ZONE='+00:00' */", replay(Setting{"time_zone", "SESSION time_zone='+00:00'"})},
		{"/*!40014 SET @OLD_UNIQUE_CHECKS=@@UNIQUE_CHECKS, UNIQUE_CHECKS=0 */", variable},
		{"/*!40101 SET character_set_client = @saved_cs_client */", variable},
		{"/*!40101 SET character_set_client = utf8 */", replay(Setting{"character_set_client", "SESSION character_set_client=utf8"})},
		{"DROP TABLE IF EXISTS `t`", ddl},
		{"CREATE TABLE `t` (\n  `id` int NOT NULL COMMENT 'a;b@c'\n) ENGINE=InnoDB\n/*!50100 PARTITION BY RANGE (`id`)\n(PARTITION p0 VALUES LESS THAN (10) ENGINE = InnoDB) */", ddl},
		{"LOCK TABLES `t` WRITE", Statement{Kind: KindLockTables, Pin: PinTableLock}},
		{"/*!40000 ALTER TABLE `t` DISABLE KEYS */", ddl},
		{"INSERT INTO `t` VALUES (1,'it\\'s; @a'),(2,_binary '\\0')", Statement{Kind: KindWrite}},
		{"UNLOCK TABLES", Statement{Kind: KindUnlockTables}},
		{"/*!50001 CREATE ALGORITHM=UNDEFINED */\n/*!50013 DEFINER=`root`@`localhost` SQL SECURITY DEFINER */\n/*!50001 VIEW `v` AS select 1 AS `a` */", ddl},
		{"/*!50003 CREATE*/ /*!50017 DEFINER=`root`@`localhost`*/ /*!50003 TRIGGER `x` BEFORE INSERT ON `t` FOR EACH ROW BEGIN SET NEW.a=1; SET @b=2; END */", ddl},
		{"/*!50106 CREATE*/ /*!50117 DEFINER=`root`@`localhost`*/ /*!50106 EVENT `e` ON SCHEDULE EVERY 1 DAY STARTS '2024-01-01' ON COMPLETION NOT PRESERVE ENABLE DO BEGIN SELECT 1; SELECT 2; END */", ddl},
		{"START TRANSACTION /*!40100 WITH CONSISTENT SNAPSHOT */", Statement{Kind: KindBegin}},
		{"SELECT /*!40001 SQL_NO_CACHE */ * FROM `t`", Statement{Kind: KindRead}},
		{"/*!40111 SET SQL_NOTES=@OLD_SQL_NOTES */", variable},
	})
}
