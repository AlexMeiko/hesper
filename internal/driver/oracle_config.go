package driver

import (
	"math"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"hesper/internal/dto"
)

var (
	oracleServiceName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.$#-]*$`)
	oracleUserName    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_$#]*$`)
	oracleHostLabel   = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
)

// NormalizeOracleParams is shared by profile persistence, connection tests, and the opener.
func NormalizeOracleParams(p *dto.ConnectionParams) *dto.AppError {
	invalid := func(msg string) *dto.AppError { return dto.NewAppError(dto.ErrInvalidArgument, msg, "") }
	if NormalizeTLSMode(p.TLS.Mode) != "disable" || p.TLS.CACertPath != "" || p.TLS.CertPath != "" || p.TLS.KeyPath != "" || (p.SSH != nil && p.SSH.Enabled) {
		return dto.NewAppError(dto.ErrUnsupported, "Oracle 目前仅支持直接 TCP 连接", "")
	}
	host := p.Host
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		ip, err := netip.ParseAddr(host[1 : len(host)-1])
		if err != nil || !ip.Is6() || ip.Zone() != "" {
			return invalid("Oracle 监听地址无效")
		}
		host = ip.String()
	}
	ip, ipErr := netip.ParseAddr(host)
	if ipErr == nil {
		if ip.Zone() != "" {
			return invalid("Oracle 监听地址无效")
		}
	} else {
		if len(host) > 253 {
			return invalid("Oracle 监听地址无效")
		}
		for _, label := range strings.Split(strings.TrimSuffix(host, "."), ".") {
			if !oracleHostLabel.MatchString(label) {
				return invalid("Oracle 监听地址无效")
			}
		}
	}
	port := p.Port
	if port == 0 {
		port = 1521
	}
	if port < 1 || port > 65535 {
		return invalid("Oracle 监听端口必须在 1 到 65535 之间")
	}
	if !oracleServiceName.MatchString(p.DefaultDatabase) {
		return invalid("请填写单一 Oracle service name")
	}
	if !oracleUserName.MatchString(p.Username) || strings.EqualFold(p.Username, "SYS") {
		return invalid("请填写普通 Oracle 账号")
	}
	if p.ConnectTimeoutS < 0 || int64(p.ConnectTimeoutS) > math.MaxInt64/int64(time.Second) {
		return invalid("Oracle 连接超时值无效")
	}
	p.Host = host
	p.Port = port
	return nil
}
