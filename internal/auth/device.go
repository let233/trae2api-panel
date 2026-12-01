// device.go 换票用的**设备身份**：EC P-256 密钥对 + 设备描述 + DeviceProof 签名。
//
// 为什么单独一个文件：客户端 1.107.x 起把 ExchangeToken 换成新接口
// （POST /trae/api/v3/oauth/ExchangeToken），body 里必须带 DeviceInfo 与 DeviceProof。
// 上游把 refreshToken **绑死在签发它的那套设备上**：device_id 换了不认，私钥换了也不认
// （实测换 device_id + 新密钥 → 401 `{"Code":"20403","Message":"Token device not match."}`）。
// 所以密钥对与 device_id 必须与 refreshToken 同生共死：登录时生成并落盘，之后每次换票复用。
//
// 字段名与取值口径逐字照抄客户端（trae/device.py device_info()），一个都不能省：
// DeviceInfo 少字段会被判设备不一致，DeviceProof 少字段会被判缺证明。
package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DeviceDesc 设备描述：新版 DeviceInfo 里除 DeviceID/MachineID 之外的那几项。
// 空字段一律用真机信息兜底（见 HostDeviceDesc），保证 DeviceInfo 永远 12 项齐全。
type DeviceDesc struct {
	Name   string // DeviceName：Windows 下是 net user 的 Full Name，兜底 hostname
	Model  string // DeviceModel：BIOS SystemProductName
	Brand  string // DeviceBrand：BIOS SystemManufacturer
	CPU    string // DeviceCPU：ProcessorNameString
	OSInfo string // OSInfo："Windows 11"（按 build 号判）
	OSVer  string // OSVersion：注册表 ProductName，如 "Windows 11 Pro for Workstations"
}

// 真机信息只探一次：每次换票都跑 4 条 reg + 1 条 net 太贵，而这些值一台机器上不会变。
var (
	hostDescOnce sync.Once
	hostDesc     DeviceDesc
)

// HostDeviceDesc 返回本机设备描述（缓存）。探测失败一律回落到不会出错的值。
func HostDeviceDesc() DeviceDesc {
	hostDescOnce.Do(func() { hostDesc = probeHostDesc() })
	return hostDesc
}

func probeHostDesc() DeviceDesc {
	d := DeviceDesc{
		Name:   hostFullName(),
		Model:  regValue(`HARDWARE\DESCRIPTION\System\BIOS`, "SystemProductName"),
		Brand:  regValue(`HARDWARE\DESCRIPTION\System\BIOS`, "SystemManufacturer"),
		CPU:    regValue(`HARDWARE\DESCRIPTION\System\CentralProcessor\0`, "ProcessorNameString"),
		OSVer:  regValue(`SOFTWARE\Microsoft\Windows NT\CurrentVersion`, "ProductName"),
		OSInfo: osInfoName(regValue(`SOFTWARE\Microsoft\Windows NT\CurrentVersion`, "CurrentBuildNumber")),
	}
	if d.Model == "" {
		d.Model = runtime.GOARCH
	}
	if d.Brand == "" {
		d.Brand = runtime.GOARCH
	}
	if d.CPU == "" {
		d.CPU = firstNonEmpty(os.Getenv("PROCESSOR_IDENTIFIER"), runtime.GOARCH)
	}
	if d.OSVer == "" {
		d.OSVer = firstNonEmpty(os.Getenv("OS"), runtime.GOOS)
	}
	if d.OSInfo == "" {
		d.OSInfo = runtime.GOOS
	}
	if d.Name == "" {
		d.Name = hostname()
	}
	return d
}

// osInfoName 按 build 号给系统大类名（与 Electron 的 os.release() 口径对齐：
// 10.0.26100 → Windows 11）。非 Windows 直接用 GOOS。
func osInfoName(build string) string {
	if runtime.GOOS != "windows" {
		return runtime.GOOS
	}
	n, _ := strconv.Atoi(strings.TrimSpace(build))
	if n >= 22000 {
		return "Windows 11"
	}
	return "Windows 10"
}

// regValue 读 HKLM 下一个字符串值；非 Windows、无 reg.exe、超时、读不到都返回空串。
// 不引 golang.org/x/sys：为一个设备描述加一条依赖不值得。
func regValue(subKey, name string) string {
	if runtime.GOOS != "windows" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "reg", "query", `HKLM\`+subKey, "/v", name).Output()
	if err != nil {
		return ""
	}
	return parseRegValue(string(out), name)
}

// parseRegValue 从 reg query 输出里取那一行值：`    ProcessorNameString    REG_SZ    Intel(R) ...`。
func parseRegValue(out, name string) string {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, name) {
			continue
		}
		rest := strings.TrimSpace(trimmed[len(name):])
		if !strings.HasPrefix(rest, "REG_") {
			continue // 值名只是另一条更长值名的前缀（如 ProductName 与 ProductNameX）
		}
		fields := strings.Fields(rest) // 第 1 段是类型，其余是值（值里可能有空格）
		if len(fields) < 2 {
			return ""
		}
		return strings.TrimSpace(strings.Join(fields[1:], " "))
	}
	return ""
}

// hostFullName 用户名全称：`net user <user>` 的 Full Name 行；兜底 hostname。
// 客户端上报的就是这个（DeviceName 不是机器名）。
func hostFullName() string {
	if runtime.GOOS == "windows" {
		name := ""
		if u, err := user.Current(); err == nil {
			name = u.Username
		}
		if i := strings.LastIndexAny(name, `\/`); i >= 0 {
			name = name[i+1:]
		}
		if name != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if out, err := exec.CommandContext(ctx, "net", "user", name).Output(); err == nil {
				for _, line := range strings.Split(string(out), "\n") {
					if idx := strings.Index(line, "Full Name"); idx >= 0 {
						if v := strings.TrimSpace(line[idx+len("Full Name"):]); v != "" {
							return v
						}
					}
				}
			}
		}
	}
	return hostname()
}

func hostname() string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return runtime.GOOS
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// GenerateDeviceKeyPair 生成设备密钥对：私钥 PKCS8 PEM、公钥 SPKI PEM（与客户端同形）。
// 用 P-256（客户端 hWe() 就是 EC P-256），换成别的曲线签名能过但设备校验口径可能不同。
func GenerateDeviceKeyPair() (privPEM, pubPEM string, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", fmt.Errorf("generate device key: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", "", fmt.Errorf("marshal device private key: %w", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return "", "", fmt.Errorf("marshal device public key: %w", err)
	}
	privPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	pubPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))
	return privPEM, pubPEM, nil
}

// ProofMessage 拼 DeviceProof 的待签串，逐字符对齐客户端：
//
//	"POST" + "\n" + path + "\n" + clientID + "\n" + refreshToken + "\n" + ts + "\n" + nonce
//
// ts 必须是十进制字符串（客户端是 str(int(time.time()))），写成毫秒或带小数点都验不过。
func ProofMessage(method, path, clientID, refreshToken string, ts int64, nonce string) string {
	return strings.Join([]string{method, path, clientID, refreshToken, strconv.FormatInt(ts, 10), nonce}, "\n")
}

// SignDeviceProof 用设备私钥（PKCS8 PEM）对 DeviceProof 待签串做 ECDSA P-256 + SHA-256，
// 输出 base64(DER)。上游只认 DER 再 base64 的形状；JOSE 形状（r||s）验不过。
func SignDeviceProof(privPEM, method, path, clientID, refreshToken string, ts int64, nonce string) (string, error) {
	key, err := parseDevicePrivateKey(privPEM)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256([]byte(ProofMessage(method, path, clientID, refreshToken, ts, nonce)))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign device proof: %w", err)
	}
	der, err := derEncodeSignature(r, s)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(der), nil
}

func parseDevicePrivateKey(privPEM string) (*ecdsa.PrivateKey, error) {
	privPEM = strings.TrimSpace(privPEM)
	if privPEM == "" {
		return nil, fmt.Errorf("no device private key")
	}
	block, _ := pem.Decode([]byte(privPEM))
	if block == nil {
		return nil, fmt.Errorf("device private key: not PEM")
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		ec, ok := k.(*ecdsa.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("device private key: not EC")
		}
		return ec, nil
	}
	// 也收一把 SEC1（"EC PRIVATE KEY"）：别处导出可能不是 PKCS8，没必要因此不认。
	if ec, err := x509.ParseECPrivateKey(block.Bytes); err == nil {
		return ec, nil
	}
	return nil, fmt.Errorf("device private key: unsupported encoding")
}

// derEncodeSignature 把 (r,s) 编成 ASN.1 DER SEQUENCE{INTEGER r, INTEGER s}。
// 自己编省掉给 ecdsa 追加一个 ASN.1 依赖；签名对象只有两个 INTEGER，形状固定。
func derEncodeSignature(r, s *big.Int) ([]byte, error) {
	enc := func(v *big.Int) []byte {
		b := v.Bytes()
		if len(b) == 0 || b[0]&0x80 != 0 {
			b = append([]byte{0}, b...) // 最高位为 1 时要补前导 0，否则被读成负数
		}
		return append([]byte{0x02, byte(len(b))}, b...)
	}
	body := append(enc(r), enc(s)...)
	if len(body) > 0x7f {
		return nil, fmt.Errorf("device proof signature too long")
	}
	return append([]byte{0x30, byte(len(body))}, body...), nil
}

// NewNonce 生成非重复随机串（n 字节 hex，客户端是 16 字节 → 32 字符）。
func NewNonce(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("nonce: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// NewDeviceID 生成客户端同形的数字设备号（uuid4.int % 10^15，15 位十进制）。
// 老代码用 32 位 hex，上游也照收；但能让它长得像真机就别留指纹。
func NewDeviceID() string {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000_000_000_000))
	if err != nil {
		return strconv.FormatInt(time.Now().UnixNano()%1_000_000_000_000_000, 10)
	}
	return n.String()
}

// PublicKeyPEMFromPrivate 从私钥 PEM 推出 SPKI 公钥 PEM。
// 只留了私钥的导出（很常见）靠它补公钥：DeviceInfo 必须带 DevicePublicKey，
// 而这时候**不能**重新生成密钥对——那会把 refreshToken 换成 20403。
func PublicKeyPEMFromPrivate(privPEM string) (string, error) {
	key, err := parseDevicePrivateKey(privPEM)
	if err != nil {
		return "", err
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return "", fmt.Errorf("marshal device public key: %w", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), nil
}
