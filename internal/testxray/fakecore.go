package testxray

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	statsService "github.com/xtls/xray-core/app/stats/command"
	"google.golang.org/grpc"
)

type statsServer struct {
	statsService.UnimplementedStatsServiceServer
	started time.Time
}

func (s *statsServer) GetSysStats(context.Context, *statsService.SysStatsRequest) (*statsService.SysStatsResponse, error) {
	return &statsService.SysStatsResponse{Uptime: uint32(time.Since(s.started).Seconds())}, nil
}

func (s *statsServer) QueryStats(context.Context, *statsService.QueryStatsRequest) (*statsService.QueryStatsResponse, error) {
	return &statsService.QueryStatsResponse{}, nil
}

type fakeConfig struct {
	API *struct {
		Tag string `json:"tag"`
	} `json:"api"`
	Inbounds []struct {
		Tag            string          `json:"tag"`
		Listen         json.RawMessage `json:"listen"`
		Port           int             `json:"port"`
		Protocol       string          `json:"protocol"`
		Settings       json.RawMessage `json:"settings"`
		StreamSettings json.RawMessage `json:"streamSettings"`
	} `json:"inbounds"`
}

// runCore is the stand-in core: it binds the config's listeners and waits to be killed.
func runCore(args []string) {
	flags := flag.NewFlagSet("testxray", flag.ExitOnError)
	cfgPath := flags.String("c", "", "config path")
	_ = flags.Parse(args)
	if *cfgPath == "" {
		os.Exit(2)
	}
	if ms, _ := strconv.Atoi(os.Getenv("TESTXRAY_EXIT_AFTER_MS")); ms > 0 {
		time.Sleep(time.Duration(ms) * time.Millisecond)
		os.Exit(23)
	}
	if ms, _ := strconv.Atoi(os.Getenv("TESTXRAY_DELAY_MS")); ms > 0 {
		time.Sleep(time.Duration(ms) * time.Millisecond)
	}

	var raw []byte
	var err error
	if *cfgPath == "stdin:" {
		raw, err = io.ReadAll(os.Stdin)
	} else {
		raw, err = os.ReadFile(*cfgPath)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(23)
	}
	var cfg fakeConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(23)
	}

	apiTag := "api"
	if cfg.API != nil && cfg.API.Tag != "" {
		apiTag = cfg.API.Tag
	}
	skipTag := os.Getenv("TESTXRAY_SKIP_LISTENER_TAG")
	noAPI := os.Getenv("TESTXRAY_NO_API") == "1"
	acceptDelayMS, _ := strconv.Atoi(os.Getenv("TESTXRAY_ACCEPT_DELAY_MS"))

	ctx := context.Background()
	var lc net.ListenConfig
	boundTCP := map[string]struct{}{}
	boundUDP := map[string]struct{}{}
	var closers []func()
	defer func() {
		for _, closeFn := range closers {
			closeFn()
		}
	}()

	for _, ib := range cfg.Inbounds {
		if skipTag != "" && ib.Tag == skipTag {
			continue
		}
		var listen string
		if len(ib.Listen) > 0 {
			_ = json.Unmarshal(ib.Listen, &listen)
		}
		if strings.HasPrefix(listen, "/") || strings.HasPrefix(listen, "@") {
			unixAddr := listen
			if strings.HasPrefix(unixAddr, "/") {
				if base, _, ok := strings.Cut(unixAddr, ","); ok {
					unixAddr = base
				}
				_ = os.Remove(unixAddr)
			}
			ln, err := lc.Listen(ctx, "unix", unixAddr)
			if err != nil {
				fmt.Fprintln(os.Stderr, "unix bind:", err)
				os.Exit(23)
			}
			closers = append(closers, func() { _ = ln.Close() })
			continue
		}
		if ib.Port <= 0 {
			continue
		}
		if ib.Tag == apiTag {
			if noAPI {
				continue
			}
			addr := listen
			if addr == "" {
				addr = "127.0.0.1"
			}
			hostPort := net.JoinHostPort(addr, strconv.Itoa(ib.Port))
			if _, ok := boundTCP[hostPort]; ok {
				continue
			}
			ln, err := lc.Listen(ctx, "tcp", hostPort)
			if err != nil {
				fmt.Fprintln(os.Stderr, "api bind:", err)
				os.Exit(23)
			}
			boundTCP[hostPort] = struct{}{}
			if acceptDelayMS > 0 {
				ln = &delayedAcceptListener{Listener: ln, delay: time.Duration(acceptDelayMS) * time.Millisecond}
			}
			if fwd := os.Getenv("TESTXRAY_API_FORWARD_ADDR"); fwd != "" {
				go serveTCPForward(ctx, ln, fwd)
				closers = append(closers, func() { _ = ln.Close() })
				continue
			}
			srv := grpc.NewServer()
			statsService.RegisterStatsServiceServer(srv, &statsServer{started: time.Now()})
			go func() { _ = srv.Serve(ln) }()
			closers = append(closers, func() { srv.Stop() })
			continue
		}

		needTCP, needUDP := inboundProtoTransports(ib.Protocol, ib.Settings, ib.StreamSettings)
		hostPort := net.JoinHostPort(listen, strconv.Itoa(ib.Port))
		if needTCP {
			if _, ok := boundTCP[hostPort]; !ok {
				ln, err := lc.Listen(ctx, "tcp", hostPort)
				if err != nil {
					fmt.Fprintln(os.Stderr, "tcp bind:", err)
					os.Exit(23)
				}
				boundTCP[hostPort] = struct{}{}
				closers = append(closers, func() { _ = ln.Close() })
			}
		}
		if needUDP {
			if _, ok := boundUDP[hostPort]; !ok {
				pc, err := lc.ListenPacket(ctx, "udp", hostPort)
				if err != nil {
					fmt.Fprintln(os.Stderr, "udp bind:", err)
					os.Exit(23)
				}
				boundUDP[hostPort] = struct{}{}
				closers = append(closers, func() { _ = pc.Close() })
			}
		}
	}

	// Preserve default OS SIGTERM termination so lifecycle logs observe signal=terminated.
	if os.Getenv("TESTXRAY_IGNORE_SIGTERM") == "1" {
		signal.Ignore(syscall.SIGTERM)
	}
	// A pure-Go build (darwin) with no accept loop running has no other goroutine,
	// and the runtime kills a bare select{} there as a deadlock.
	for {
		time.Sleep(time.Hour)
	}
}

type delayedAcceptListener struct {
	net.Listener
	delay time.Duration
}

func (l *delayedAcceptListener) Accept() (net.Conn, error) {
	time.Sleep(l.delay)
	return l.Listener.Accept()
}

func serveTCPForward(ctx context.Context, ln net.Listener, target string) {
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	for {
		in, err := ln.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			out, err := dialer.DialContext(ctx, "tcp", target)
			if err != nil {
				return
			}
			defer out.Close()
			go func() {
				_, _ = io.Copy(out, c)
				_ = out.Close()
			}()
			_, _ = io.Copy(c, out)
		}(in)
	}
}

func inboundProtoTransports(protocol string, settingsRaw, streamRaw json.RawMessage) (tcp, udp bool) {
	switch strings.ToLower(protocol) {
	case "wireguard", "hysteria", "masque":
		return false, true
	case "socks", "mixed":
		return true, false
	case "dokodemo-door", "tunnel", "shadowsocks":
		var s struct {
			Network        string `json:"network"`
			AllowedNetwork string `json:"allowedNetwork"`
		}
		if json.Unmarshal(settingsRaw, &s) == nil {
			netStr := s.AllowedNetwork
			if netStr == "" {
				netStr = s.Network
			}
			if netStr != "" {
				netStr = strings.ToLower(netStr)
				return strings.Contains(netStr, "tcp"), strings.Contains(netStr, "udp")
			}
		}
		return true, false
	default:
		var st struct {
			Network     string `json:"network"`
			Security    string `json:"security"`
			TLSSettings struct {
				ALPN []string `json:"alpn"`
			} `json:"tlsSettings"`
		}
		if json.Unmarshal(streamRaw, &st) == nil {
			switch strings.ToLower(st.Network) {
			case "kcp", "mkcp", "quic", "hysteria":
				return false, true
			case "xhttp", "splithttp":
				if strings.EqualFold(st.Security, "tls") && len(st.TLSSettings.ALPN) == 1 && st.TLSSettings.ALPN[0] == "h3" {
					return false, true
				}
			}
		}
		return true, false
	}
}
