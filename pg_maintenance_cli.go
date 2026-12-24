package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/pgmaintenance"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

type pgMaintSetupOutput struct {
	PGMajor              int      `json:"pg_major"`
	DataDir              string   `json:"data_dir"`
	SystemIdentifier     string   `json:"system_identifier"`
	Database             string   `json:"database"`
	Port                 int      `json:"port"`
	SocketDir            string   `json:"socket_dir"`
	PgstattupleInstalled bool     `json:"pgstattuple_installed"`
	PgstattupleAvailable bool     `json:"pgstattuple_available"`
	PgRepackInstalled    bool     `json:"pg_repack_installed"`
	PgRepackVersion      string   `json:"pg_repack_version,omitempty"`
	PgRepackAvailable    []string `json:"pg_repack_available,omitempty"`
	DataDirFuncValid     bool     `json:"data_dir_func_valid"`
	ACLPaths             []string `json:"acl_paths"`
	SettingEnabled       bool     `json:"setting_enabled"`
	ScheduleTime         string   `json:"schedule_time"`
	ScheduleDueNow       bool     `json:"schedule_due_now"`
}

func enablePostgresAutoMaintenanceSetting() error {
	if !database.IsPostgres() {
		return errors.New("automatic PostgreSQL maintenance can only be enabled when the panel uses PostgreSQL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := pgmaintenance.VerifyEnrolledForPanel(ctx, config.GetDBDSN()); err != nil {
		return err
	}
	settingService := service.SettingService{}
	if err := settingService.SetPostgresAutoMaintenanceEnabled(true); err != nil {
		return fmt.Errorf("enable PostgreSQL automatic maintenance setting: %w", err)
	}
	fmt.Println("PostgreSQL automatic maintenance enabled (schedule preserved).")
	return nil
}

func runPostgresMaintenanceSetup(args []string) {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		fmt.Fprintln(os.Stderr, "error: pg-maint-setup must run as root on Linux")
		os.Exit(1)
	}
	fs := flag.NewFlagSet("pg-maint-setup", flag.ExitOnError)
	var phase string
	var explicitDataDir string
	var pgRepackPath string
	var envPath string
	var format string
	fs.StringVar(&phase, "phase", "preflight", "Setup phase: preflight or provision")
	fs.StringVar(&explicitDataDir, "data-dir", "", "Optional expected PostgreSQL data directory")
	fs.StringVar(&pgRepackPath, "pg-repack", "", "Verified pg_repack executable path for provision phase")
	fs.StringVar(&envPath, "env-file", pgmaintenance.DefaultPanelEnvPath, "Panel environment file path")
	fs.StringVar(&format, "format", "json", "Output format: json or kv")
	_ = fs.Parse(args)

	if phase != "preflight" && phase != "provision" {
		fmt.Fprintf(os.Stderr, "error: unsupported phase %q\n", phase)
		os.Exit(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	dbType, dsn, err := pgmaintenance.ReadPanelDBEnv(envPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", pgmaintenance.SanitizeError(err))
		os.Exit(1)
	}
	if dbType != "postgres" {
		fmt.Fprintf(os.Stderr, "error: panel_not_postgres: panel is configured for %s; automatic PostgreSQL maintenance applies only to local PostgreSQL backends\n", dbType)
		os.Exit(1)
	}

	toolVersion := ""
	if phase == "provision" {
		ver, err := pgmaintenance.ReadPgRepackBinaryVersion(ctx, pgRepackPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %s\n", pgmaintenance.SanitizeError(err))
			os.Exit(1)
		}
		toolVersion = ver
	} else if pgRepackPath != "" {
		if ver, err := pgmaintenance.ReadPgRepackBinaryVersion(ctx, pgRepackPath); err == nil {
			toolVersion = ver
		}
	}

	session, err := pgmaintenance.OpenPreflightSession(ctx, dsn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", pgmaintenance.SanitizeError(err))
		os.Exit(1)
	}
	defer session.Close()

	if phase == "provision" {
		// Hold an already-provisioned host lock only; let official enrollment create new lock inodes.
		lockCtx, cancelLock := context.WithTimeout(ctx, 5*time.Second)
		hostLock, err := pgmaintenance.AcquireExistingHostLockForSetup(lockCtx, session.Config)
		cancelLock()
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %s\n", pgmaintenance.SanitizeError(err))
			os.Exit(1)
		}
		if hostLock != nil {
			defer func() { _ = hostLock.Close() }()
		}
	}

	exe, err := os.Executable()
	if err != nil || exe == "" {
		exe = "/usr/local/x-ui/x-ui"
	}
	mode := "inspect"
	if phase == "provision" {
		mode = "provision"
	}
	adminArgs := []string{
		"-u", "postgres", "--", exe, "pg-maint-admin",
		"--mode", mode,
		"--port", strconv.Itoa(session.Config.Port),
		"--database", session.Config.Database,
		"--role", session.Config.User,
		"--panel-pid", strconv.Itoa(int(session.PanelPID)),
		"--panel-db-oid", strconv.FormatUint(uint64(session.DatabaseOID), 10),
		"--panel-rel-oid", strconv.FormatUint(uint64(session.RelationOID), 10),
		"--panel-major", strconv.Itoa(session.ServerMajor),
		"--panel-app-name", session.AppName,
	}
	if session.Config.IsUnixSocket() {
		adminArgs = append(adminArgs, "--is-unix-socket", "--socket-host", session.Config.Host)
	}
	if explicitDataDir != "" {
		adminArgs = append(adminArgs, "--data-dir", explicitDataDir)
	}
	if toolVersion != "" {
		adminArgs = append(adminArgs, "--tool-version", toolVersion)
	}

	cmd := exec.CommandContext(ctx, "runuser", adminArgs...)
	// Pass zero panel credentials or PG* variables to the postgres OS-user helper.
	cmd.Env = []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"LANG=C",
		"LC_ALL=C",
		"HOME=/var/lib/postgresql",
	}
	if stateDir := strings.TrimSpace(os.Getenv(pgmaintenance.StateDirEnv)); stateDir != "" {
		cmd.Env = append(cmd.Env, pgmaintenance.StateDirEnv+"="+stateDir)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = pgmaintenance.SanitizeError(err)
		}
		fmt.Fprintf(os.Stderr, "%s\n", msg)
		os.Exit(1)
	}
	var adminRes pgmaintenance.AdminInspectResult
	if err := json.Unmarshal(stdout.Bytes(), &adminRes); err != nil {
		fmt.Fprintf(os.Stderr, "error: invalid admin helper response: %s\n", pgmaintenance.SanitizeError(err))
		os.Exit(1)
	}

	var existingState pgmaintenance.State
	if st, err := pgmaintenance.ReadState(pgmaintenance.StatePath()); err == nil {
		existingState = st
	}
	dueNow := false
	if session.HasSettings {
		dueNow = pgmaintenance.EvaluateSchedule(time.Now(), session.Settings, existingState).Due
	}
	out := pgMaintSetupOutput{
		PGMajor:              adminRes.ServerMajor,
		DataDir:              adminRes.DataDir,
		SystemIdentifier:     adminRes.SystemIdentifier,
		Database:             session.Config.Database,
		Port:                 session.Config.Port,
		SocketDir:            adminRes.SocketDir,
		PgstattupleInstalled: adminRes.PgstattupleInstalled,
		PgstattupleAvailable: adminRes.PgstattupleAvailable,
		PgRepackInstalled:    adminRes.PgRepackInstalled,
		PgRepackVersion:      adminRes.PgRepackVersion,
		PgRepackAvailable:    adminRes.PgRepackAvailable,
		DataDirFuncValid:     adminRes.DataDirFuncValid,
		ACLPaths:             adminRes.ACLPaths,
		SettingEnabled:       session.Settings.Enabled,
		ScheduleTime:         session.Settings.Time,
		ScheduleDueNow:       dueNow,
	}
	if format == "kv" {
		writeSetupKV(out)
		return
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(out); err != nil {
		fmt.Fprintf(os.Stderr, "error: encode setup output: %v\n", err)
		os.Exit(1)
	}
}

func writeSetupKV(out pgMaintSetupOutput) {
	fmt.Printf("pg_major=%d\n", out.PGMajor)
	fmt.Printf("data_dir=%s\n", out.DataDir)
	fmt.Printf("system_identifier=%s\n", out.SystemIdentifier)
	fmt.Printf("database=%s\n", out.Database)
	fmt.Printf("port=%d\n", out.Port)
	fmt.Printf("socket_dir=%s\n", out.SocketDir)
	fmt.Printf("pgstattuple_installed=%t\n", out.PgstattupleInstalled)
	fmt.Printf("pgstattuple_available=%t\n", out.PgstattupleAvailable)
	fmt.Printf("pg_repack_installed=%t\n", out.PgRepackInstalled)
	fmt.Printf("pg_repack_version=%s\n", out.PgRepackVersion)
	fmt.Printf("pg_repack_available=%s\n", strings.Join(out.PgRepackAvailable, ","))
	fmt.Printf("data_dir_func_valid=%t\n", out.DataDirFuncValid)
	fmt.Printf("setting_enabled=%t\n", out.SettingEnabled)
	fmt.Printf("schedule_time=%s\n", out.ScheduleTime)
	fmt.Printf("schedule_due_now=%t\n", out.ScheduleDueNow)
	for _, p := range out.ACLPaths {
		fmt.Printf("acl_path=%s\n", p)
	}
}

func runPostgresMaintenanceAdmin(args []string) {
	fs := flag.NewFlagSet("pg-maint-admin", flag.ExitOnError)
	var mode string
	var req pgmaintenance.AdminRequest
	var panelPID int
	var dbOID, relOID uint64
	fs.StringVar(&mode, "mode", "inspect", "Admin mode: inspect or provision")
	fs.IntVar(&req.Port, "port", 0, "PostgreSQL port")
	fs.StringVar(&req.Database, "database", "", "PostgreSQL database")
	fs.StringVar(&req.PanelRole, "role", "", "Panel PostgreSQL role")
	fs.IntVar(&panelPID, "panel-pid", 0, "Live panel backend PID")
	fs.Uint64Var(&dbOID, "panel-db-oid", 0, "Panel database OID")
	fs.Uint64Var(&relOID, "panel-rel-oid", 0, "Panel public.clients OID")
	fs.IntVar(&req.PanelMajor, "panel-major", 0, "Panel PostgreSQL major")
	fs.StringVar(&req.PanelAppName, "panel-app-name", "", "Live panel application_name")
	fs.BoolVar(&req.IsUnixSocket, "is-unix-socket", false, "Panel uses Unix socket")
	fs.StringVar(&req.SocketHost, "socket-host", "", "Panel Unix socket directory")
	fs.StringVar(&req.ExplicitDataDir, "data-dir", "", "Optional expected data directory")
	fs.StringVar(&req.ToolVersion, "tool-version", "", "Verified pg_repack client version")
	_ = fs.Parse(args)
	req.PanelPID = int32(panelPID)
	req.PanelDBOID = uint32(dbOID)
	req.PanelRelOID = uint32(relOID)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	var res pgmaintenance.AdminInspectResult
	var err error
	switch mode {
	case "inspect":
		res, err = pgmaintenance.InspectLocalClusterAsAdmin(ctx, req)
	case "provision":
		res, err = pgmaintenance.ProvisionDatabaseAsAdmin(ctx, req)
	default:
		fmt.Fprintf(os.Stderr, "error: unsupported admin mode %q\n", mode)
		os.Exit(1)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", pgmaintenance.SanitizeError(err))
		os.Exit(1)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(res); err != nil {
		fmt.Fprintf(os.Stderr, "error: encode admin result: %v\n", err)
		os.Exit(1)
	}
}

func runPostgresMaintenanceStatus(args []string) {
	fs := flag.NewFlagSet("pg-maint-status", flag.ExitOnError)
	var asJSON bool
	var format string
	var envPath string
	fs.BoolVar(&asJSON, "json", false, "Print status as JSON")
	fs.StringVar(&format, "format", "text", "Output format: text, json, or kv")
	fs.StringVar(&envPath, "env-file", pgmaintenance.DefaultPanelEnvPath, "Panel environment file path")
	_ = fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	st := pgmaintenance.InspectHostStatus(ctx, envPath)
	if asJSON || format == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(st)
		return
	}
	if format == "kv" {
		fmt.Printf("host_supported=%t\n", st.HostSupported)
		fmt.Printf("backend=%s\n", st.Backend)
		fmt.Printf("enrolled=%t\n", st.Enrolled)
		fmt.Printf("enrolled_matches_panel=%t\n", st.EnrolledMatchesPanel)
		fmt.Printf("setting_enabled=%t\n", st.SettingEnabled)
		fmt.Printf("schedule_time=%s\n", st.ScheduleTime)
		fmt.Printf("schedule_due_now=%t\n", st.ScheduleDueNow)
		fmt.Printf("panel_status=%s\n", st.PanelStatus)
		fmt.Printf("runner_observed_fresh=%t\n", st.RunnerObservedFresh)
		fmt.Printf("last_outcome=%s\n", st.LastOutcome)
		fmt.Printf("last_reason=%s\n", st.LastReason)
		fmt.Printf("marker_state=%s\n", st.MarkerState)
		fmt.Printf("recovery_required=%t\n", st.RecoveryRequired)
		fmt.Printf("preflight_ok=%t\n", st.PreflightOK)
		fmt.Printf("preflight_reason=%s\n", st.PreflightReason)
		fmt.Printf("preflight_guidance=%s\n", strings.ReplaceAll(st.PreflightGuidance, "\n", " "))
		return
	}
	fmt.Printf("Backend: %s\n", st.Backend)
	fmt.Printf("Host supported: %t\n", st.HostSupported)
	fmt.Printf("Enrolled: %t (matches active target: %t)\n", st.Enrolled, st.EnrolledMatchesPanel)
	if st.Enrolled {
		fmt.Printf("Enrolled target: database=%s port=%d pg_repack=%s pgstattuple=%s\n",
			st.EnrolledDatabase, st.EnrolledPort, st.PgRepackVersion, st.PgstattupleVersion)
	}
	fmt.Printf("Panel setting enabled: %t (schedule: %s server-local)\n", st.SettingEnabled, st.ScheduleTime)
	fmt.Printf("Panel readiness status: %s\n", st.PanelStatus)
	fmt.Printf("Verified runner observation fresh: %t", st.RunnerObservedFresh)
	if st.LastObservedUTC != "" {
		fmt.Printf(" (last observed: %s)", st.LastObservedUTC)
	}
	fmt.Println()
	if st.LastOutcome != "" {
		fmt.Printf("Last runner outcome: %s", st.LastOutcome)
		if st.LastReason != "" {
			fmt.Printf(" (%s)", st.LastReason)
		}
		fmt.Println()
	}
	if st.LastSuccessUTC != "" {
		fmt.Printf("Last verified compaction: %s\n", st.LastSuccessUTC)
	}
	if st.MarkerState != "absent" || st.RecoveryRequired {
		fmt.Printf("Recovery required: %t (marker: %s)\n", st.RecoveryRequired, st.MarkerState)
	}
	if !st.PreflightOK && st.PreflightReason != "" {
		fmt.Printf("Preflight issue: %s\n", st.PreflightReason)
		if st.PreflightGuidance != "" {
			fmt.Printf("Guidance: %s\n", st.PreflightGuidance)
		}
	}
}
