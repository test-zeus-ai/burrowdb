package server

import (
	"fmt"
	"os"
	"strconv"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// Settings from the environment, so a deploy (compose, Helm, Terraform) can declare file storage, mail, the
// app URL, backups and the first superuser instead of clicking through the dashboard. They are applied by the
// process that runs migrations (the migrate step, or role all at start), never by every replica at once.
//
// A setting is only written when its variable is set; anything not named here stays as the dashboard left it.
//
//	BURROW_APP_NAME, BURROW_APP_URL, BURROW_SENDER_NAME, BURROW_SENDER_ADDRESS
//	BURROW_S3_ENDPOINT, BURROW_S3_BUCKET, BURROW_S3_REGION, BURROW_S3_ACCESS_KEY, BURROW_S3_SECRET,
//	BURROW_S3_FORCE_PATH_STYLE                        files on S3-compatible storage (enabled when BUCKET is set)
//	BURROW_BACKUPS_CRON, BURROW_BACKUPS_MAX_KEEP      scheduled backups
//	BURROW_BACKUPS_S3_BUCKET (+ the other S3 values)  backups on S3-compatible storage; unset fields fall back to BURROW_S3_*
//	BURROW_SMTP_HOST, BURROW_SMTP_PORT, BURROW_SMTP_USERNAME, BURROW_SMTP_PASSWORD, BURROW_SMTP_TLS, BURROW_SMTP_AUTH_METHOD
//	BURROW_SUPERUSER_EMAIL, BURROW_SUPERUSER_PASSWORD  create the superuser if it does not exist (never resets a password)
func ApplySettingsFromEnv(app core.App) (changed []string, err error) {
	s, err := app.Settings().Clone()
	if err != nil {
		return nil, err
	}
	set := func(name string, dst *string, key string) {
		if v, ok := os.LookupEnv(key); ok && *dst != v {
			*dst = v
			changed = append(changed, name)
		}
	}
	setBool := func(name string, dst *bool, key string) error {
		v, ok := os.LookupEnv(key)
		if !ok {
			return nil
		}
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		if *dst != b {
			*dst = b
			changed = append(changed, name)
		}
		return nil
	}
	setInt := func(name string, dst *int, key string) error {
		v, ok := os.LookupEnv(key)
		if !ok {
			return nil
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		if *dst != n {
			*dst = n
			changed = append(changed, name)
		}
		return nil
	}

	set("meta.appName", &s.Meta.AppName, "BURROW_APP_NAME")
	set("meta.appURL", &s.Meta.AppURL, "BURROW_APP_URL")
	set("meta.senderName", &s.Meta.SenderName, "BURROW_SENDER_NAME")
	set("meta.senderAddress", &s.Meta.SenderAddress, "BURROW_SENDER_ADDRESS")

	if os.Getenv("BURROW_S3_BUCKET") != "" {
		if !s.S3.Enabled {
			s.S3.Enabled = true
			changed = append(changed, "s3.enabled")
		}
		set("s3.bucket", &s.S3.Bucket, "BURROW_S3_BUCKET")
		set("s3.endpoint", &s.S3.Endpoint, "BURROW_S3_ENDPOINT")
		set("s3.region", &s.S3.Region, "BURROW_S3_REGION")
		set("s3.accessKey", &s.S3.AccessKey, "BURROW_S3_ACCESS_KEY")
		set("s3.secret", &s.S3.Secret, "BURROW_S3_SECRET")
		if err := setBool("s3.forcePathStyle", &s.S3.ForcePathStyle, "BURROW_S3_FORCE_PATH_STYLE"); err != nil {
			return nil, err
		}
	}

	set("backups.cron", &s.Backups.Cron, "BURROW_BACKUPS_CRON")
	if err := setInt("backups.cronMaxKeep", &s.Backups.CronMaxKeep, "BURROW_BACKUPS_MAX_KEEP"); err != nil {
		return nil, err
	}
	if os.Getenv("BURROW_BACKUPS_S3_BUCKET") != "" {
		if !s.Backups.S3.Enabled {
			s.Backups.S3.Enabled = true
			changed = append(changed, "backups.s3.enabled")
		}
		for _, f := range []struct {
			name string
			dst  *string
			key  string
		}{
			{"backups.s3.bucket", &s.Backups.S3.Bucket, "BURROW_BACKUPS_S3_BUCKET"},
			{"backups.s3.endpoint", &s.Backups.S3.Endpoint, "BURROW_BACKUPS_S3_ENDPOINT"},
			{"backups.s3.region", &s.Backups.S3.Region, "BURROW_BACKUPS_S3_REGION"},
			{"backups.s3.accessKey", &s.Backups.S3.AccessKey, "BURROW_BACKUPS_S3_ACCESS_KEY"},
			{"backups.s3.secret", &s.Backups.S3.Secret, "BURROW_BACKUPS_S3_SECRET"},
		} {
			key := f.key
			if _, ok := os.LookupEnv(key); !ok {
				key = "BURROW_S3_" + key[len("BURROW_BACKUPS_S3_"):]
			}
			set(f.name, f.dst, key)
		}
		key := "BURROW_BACKUPS_S3_FORCE_PATH_STYLE"
		if _, ok := os.LookupEnv(key); !ok {
			key = "BURROW_S3_FORCE_PATH_STYLE"
		}
		if err := setBool("backups.s3.forcePathStyle", &s.Backups.S3.ForcePathStyle, key); err != nil {
			return nil, err
		}
	}

	if os.Getenv("BURROW_SMTP_HOST") != "" {
		if !s.SMTP.Enabled {
			s.SMTP.Enabled = true
			changed = append(changed, "smtp.enabled")
		}
		set("smtp.host", &s.SMTP.Host, "BURROW_SMTP_HOST")
		set("smtp.username", &s.SMTP.Username, "BURROW_SMTP_USERNAME")
		set("smtp.password", &s.SMTP.Password, "BURROW_SMTP_PASSWORD")
		set("smtp.authMethod", &s.SMTP.AuthMethod, "BURROW_SMTP_AUTH_METHOD")
		if err := setInt("smtp.port", &s.SMTP.Port, "BURROW_SMTP_PORT"); err != nil {
			return nil, err
		}
		if err := setBool("smtp.tls", &s.SMTP.TLS, "BURROW_SMTP_TLS"); err != nil {
			return nil, err
		}
	}

	if len(changed) > 0 {
		if err := app.Save(s); err != nil {
			return nil, fmt.Errorf("save settings from environment: %w", err)
		}
	}

	if email := os.Getenv("BURROW_SUPERUSER_EMAIL"); email != "" {
		created, err := ensureSuperuser(app, email, os.Getenv("BURROW_SUPERUSER_PASSWORD"))
		if err != nil {
			return changed, err
		}
		if created {
			changed = append(changed, "superuser "+email)
		}
	}
	return changed, nil
}

// ensureSuperuser creates the first superuser from BURROW_SUPERUSER_EMAIL/PASSWORD. It only bootstraps an install: once
// any real superuser exists nothing is created, so a superuser deleted on purpose is not brought back by the next migrate
// or restart. Two replicas starting together may both try; the loser finds the account the winner created.
func ensureSuperuser(app core.App, email, password string) (bool, error) {
	if _, err := app.FindAuthRecordByEmail(core.CollectionNameSuperusers, email); err == nil {
		return false, nil
	}
	existing, err := app.CountRecords(core.CollectionNameSuperusers,
		dbx.Not(dbx.HashExp{core.FieldNameEmail: core.DefaultInstallerEmail}))
	if err != nil {
		return false, fmt.Errorf("count superusers: %w", err)
	}
	if existing > 0 {
		return false, nil
	}
	if password == "" {
		return false, fmt.Errorf("BURROW_SUPERUSER_PASSWORD is required to create %s", email)
	}
	col, err := app.FindCachedCollectionByNameOrId(core.CollectionNameSuperusers)
	if err != nil {
		return false, err
	}
	rec := core.NewRecord(col)
	rec.SetEmail(email)
	rec.SetPassword(password)
	if err := app.Save(rec); err != nil {
		if _, findErr := app.FindAuthRecordByEmail(core.CollectionNameSuperusers, email); findErr == nil {
			return false, nil // another replica created it first
		}
		return false, fmt.Errorf("create superuser %s: %w", email, err)
	}
	return true, nil
}
