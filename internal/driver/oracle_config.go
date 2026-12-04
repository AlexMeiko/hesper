package driver

import (
	"fmt"
	"math"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"hesper/internal/dto"
)

// Oracle-specific CompareStrategy values shared between internal/driver/oracle and internal/changeset.
const (
	CompareOracleNumber       CompareStrategy = "oracle_number"
	CompareOracleString       CompareStrategy = "oracle_string"
	CompareOracleChar         CompareStrategy = "oracle_char"
	CompareOracleDate         CompareStrategy = "oracle_date"
	CompareOracleTimestamp    CompareStrategy = "oracle_timestamp"
	CompareOracleTimestampTZ  CompareStrategy = "oracle_timestamp_tz"
	CompareOracleTimestampLTZ CompareStrategy = "oracle_timestamp_ltz"
	CompareOracleBool         CompareStrategy = "oracle_bool"
)

// OracleNumberParam carries a validated exact decimal/scientific string literal for
// Oracle NUMBER/FLOAT bind parameters so internal/driver/oracle encodes it directly
// into Oracle's binary NUMBER wire representation without float64 rounding or
// session NLS_NUMERIC_CHARACTERS dependence.
type OracleNumberParam string

func (p OracleNumberParam) String() string {
	return string(p)
}

var (
	oracleServiceName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.$#-]*$`)
	oracleUserName    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_$#]*$`)
	oracleHostLabel   = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
)

// NormalizeOracleParams is shared by profile persistence, connection tests, and the opener.
func NormalizeOracleParams(p *dto.ConnectionParams) *dto.AppError {
	invalid := func(msg string) *dto.AppError { return dto.NewAppError(dto.ErrInvalidArgument, msg, "") }
	tlsMode := NormalizeTLSMode(p.TLS.Mode)
	switch tlsMode {
	case "disable", "verify-full":
	case "prefer", "require", "verify-ca":
		return dto.NewAppError(
			dto.ErrUnsupported,
			fmt.Sprintf("Oracle 暂不支持 TLS %s 模式，仅支持 disable (TCP) 或 verify-full (TCPS)", tlsMode),
			"supported Oracle TLS modes: disable, verify-full",
		)
	default:
		return dto.NewAppError(
			dto.ErrInvalidArgument,
			fmt.Sprintf("不支持的 TLS 模式: %s", p.TLS.Mode),
			"supported Oracle TLS modes: disable, verify-full",
		)
	}
	if tlsErr := ValidateTLSConfig(p.TLS); tlsErr != nil {
		return tlsErr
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
		if tlsMode == "verify-full" {
			port = 2484
		} else {
			port = 1521
		}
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
	p.TLS.Mode = tlsMode
	p.TLS.CACertPath = strings.TrimSpace(p.TLS.CACertPath)
	p.TLS.CertPath = strings.TrimSpace(p.TLS.CertPath)
	p.TLS.KeyPath = strings.TrimSpace(p.TLS.KeyPath)
	return nil
}
