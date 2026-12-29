// Package store journals cloud intents before their side effects.
package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"syscall"

	_ "modernc.org/sqlite"
	"spot-ci-runner/internal/model"
)

type DB struct {
	db   *sql.DB
	lock *os.File
}

func Open(path string) (*DB, error) {
	// BSD flock on the database itself interferes with SQLite locks on macOS.
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("acquiring single-controller lock: %w", err)
	}
	dbFile, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		f.Close()
		return nil, err
	}
	dbFile.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		f.Close()
		return nil, err
	}
	s := &DB{db, f}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
 PRAGMA synchronous=FULL;
 CREATE TABLE IF NOT EXISTS pools (pool TEXT PRIMARY KEY, identity TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS leases (token TEXT PRIMARY KEY, pool TEXT NOT NULL, data BLOB NOT NULL);
 CREATE TABLE IF NOT EXISTS history (at TEXT DEFAULT CURRENT_TIMESTAMP, pool TEXT, token TEXT, phase TEXT, instance TEXT, runner TEXT, region TEXT, zone TEXT, machine TEXT, hourly REAL);
 `)
	if err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}
func (s *DB) Close() error { return errors.Join(s.db.Close(), s.lock.Close()) }

// Bind prevents a configuration edit from moving a running lease across trust boundaries.
func (s *DB) Bind(pool, identity string) error {
	_, err := s.db.Exec(`INSERT INTO pools VALUES (?,?) ON CONFLICT(pool) DO UPDATE SET identity=excluded.identity WHERE NOT EXISTS(SELECT 1 FROM leases WHERE pool=?)`, pool, identity, pool)
	if err != nil {
		return err
	}
	var existing string
	if err = s.db.QueryRow("SELECT identity FROM pools WHERE pool=?", pool).Scan(&existing); err != nil {
		return err
	}
	if existing != identity {
		return fmt.Errorf("pool %q still has leases for another provider, owner or GitHub target", pool)
	}
	return nil
}
func (s *DB) Load(pool string) ([]model.Lease, error) {
	rows, err := s.db.Query("SELECT data FROM leases WHERE pool=? ORDER BY rowid", pool)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []model.Lease
	for rows.Next() {
		var b []byte
		var l model.Lease
		if err = rows.Scan(&b); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(b, &l); err != nil {
			return nil, err
		}
		all = append(all, l)
	}
	return all, rows.Err()
}
func (s *DB) Save(l model.Lease, transition bool) error {
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if l.Phase == model.Retired && l.Runner == "" && l.SlotCount() == 0 {
		_, err = tx.Exec("DELETE FROM leases WHERE token=?", l.Token)
	} else {
		_, err = tx.Exec("INSERT INTO leases VALUES (?,?,?) ON CONFLICT(token) DO UPDATE SET data=excluded.data", l.Token, l.Pool, b)
	}
	if err != nil {
		return err
	}
	if transition {
		_, err = tx.Exec("INSERT INTO history(pool,token,phase,instance,runner,region,zone,machine,hourly) VALUES (?,?,?,?,?,?,?,?,?)", l.Pool, l.Token, l.Phase, l.ID, l.Runner, l.Offer.Region, l.Offer.Zone, l.Offer.Type, l.Offer.HourlyPrice)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}
