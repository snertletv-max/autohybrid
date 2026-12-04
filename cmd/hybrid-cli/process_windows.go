//go:build windows

package main

import (
	"encoding/binary"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"unsafe"
)

const (
	procQueryLimitedInfo = 0x1000
	afInetTCP            = 2
	tcpTableOwnerPIDAll  = 5
)

var (
	procKernel32DLL       = syscall.NewLazyDLL("kernel32.dll")
	fnQueryFullProcNameW  = procKernel32DLL.NewProc("QueryFullProcessImageNameW")
	procIphlpapiDLL       = syscall.NewLazyDLL("iphlpapi.dll")
	fnGetExtendedTcpTable = procIphlpapiDLL.NewProc("GetExtendedTcpTable")
)

type ProcessNode struct {
	PID      uint32         `json:"pid"`
	PPID     uint32         `json:"ppid"`
	Name     string         `json:"name"`
	Path     string         `json:"path,omitempty"`
	HasNet   bool           `json:"has_net"`
	RuleKey  string         `json:"rule_key"`
	Children []*ProcessNode `json:"children,omitempty"`
}

type ProcessInfo struct {
	PID  uint32
	PPID uint32
	Name string
	Path string
}

func queryProcessImagePath(pid uint32) string {
	if pid == 0 {
		return ""
	}
	h, err := syscall.OpenProcess(procQueryLimitedInfo, false, pid)
	if err != nil {
		return ""
	}
	defer syscall.CloseHandle(h)

	buf := make([]uint16, 1024)
	size := uint32(len(buf))
	r1, _, _ := fnQueryFullProcNameW.Call(
		uintptr(h),
		0,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&size)),
	)
	if r1 == 0 || size == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:size])
}

func snapshotTCPPortOwners() (portToPID map[int]uint32, activePIDs map[uint32]bool) {
	portToPID = make(map[int]uint32)
	activePIDs = make(map[uint32]bool)

	var size uint32
	_, _, _ = fnGetExtendedTcpTable.Call(
		0,
		uintptr(unsafe.Pointer(&size)),
		0,
		afInetTCP,
		tcpTableOwnerPIDAll,
		0,
	)
	if size == 0 {
		return portToPID, activePIDs
	}

	buf := make([]byte, size+4096)
	bufSize := uint32(len(buf))
	ret, _, _ := fnGetExtendedTcpTable.Call(
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&bufSize)),
		0,
		afInetTCP,
		tcpTableOwnerPIDAll,
		0,
	)
	if ret != 0 || len(buf) < 4 {
		return portToPID, activePIDs
	}

	count := int(binary.LittleEndian.Uint32(buf[0:4]))
	const rowSize = 24
	if count <= 0 || 4+count*rowSize > len(buf) {
		return portToPID, activePIDs
	}

	for i := 0; i < count; i++ {
		off := 4 + i*rowSize
		localPortRaw := binary.LittleEndian.Uint32(buf[off+8 : off+12])
		port := int(((localPortRaw & 0xff) << 8) | ((localPortRaw >> 8) & 0xff))
		pid := binary.LittleEndian.Uint32(buf[off+20 : off+24])
		if pid > 0 {
			activePIDs[pid] = true
			if port > 0 {
				portToPID[port] = pid
			}
		}
	}
	return portToPID, activePIDs
}

func snapshotAllProcesses() map[uint32]*ProcessInfo {
	result := make(map[uint32]*ProcessInfo)
	snap, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return result
	}
	defer syscall.CloseHandle(snap)

	var pe syscall.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	if err := syscall.Process32First(snap, &pe); err != nil {
		return result
	}

	for {
		name := syscall.UTF16ToString(pe.ExeFile[:])
		if pe.ProcessID > 0 && name != "" {
			result[pe.ProcessID] = &ProcessInfo{
				PID:  pe.ProcessID,
				PPID: pe.ParentProcessID,
				Name: name,
			}
		}
		if err := syscall.Process32Next(snap, &pe); err != nil {
			break
		}
	}
	return result
}

func LookupProcessByLocalPort(localPort int) (pid uint32, name string, exePath string) {
	if localPort <= 0 {
		return 0, "", ""
	}
	portToPID, _ := snapshotTCPPortOwners()
	pid = portToPID[localPort]
	if pid == 0 {
		return 0, "", ""
	}
	exePath = queryProcessImagePath(pid)
	if exePath != "" {
		name = filepath.Base(exePath)
		return pid, name, exePath
	}
	procs := snapshotAllProcesses()
	if p, ok := procs[pid]; ok {
		return pid, p.Name, ""
	}
	return pid, "", ""
}

func GetProcessTree() []*ProcessNode {
	_, activePIDs := snapshotTCPPortOwners()
	procs := snapshotAllProcesses()

	nodes := make(map[uint32]*ProcessNode, len(procs))
	for pid, info := range procs {
		exePath := queryProcessImagePath(pid)
		ruleKey := strings.ToLower(info.Name)
		if exePath != "" {
			ruleKey = strings.ToLower(exePath)
		}
		nodes[pid] = &ProcessNode{
			PID:     pid,
			PPID:    info.PPID,
			Name:    info.Name,
			Path:    exePath,
			HasNet:  activePIDs[pid],
			RuleKey: ruleKey,
		}
	}

	var roots []*ProcessNode
	for _, node := range nodes {
		if parent, ok := nodes[node.PPID]; ok && node.PPID != node.PID {
			parent.Children = append(parent.Children, node)
		} else {
			roots = append(roots, node)
		}
	}

	var propagateNet func(n *ProcessNode) bool
	propagateNet = func(n *ProcessNode) bool {
		has := n.HasNet
		for _, ch := range n.Children {
			if propagateNet(ch) {
				has = true
			}
		}
		n.HasNet = has
		sort.Slice(n.Children, func(i, j int) bool {
			if n.Children[i].HasNet != n.Children[j].HasNet {
				return n.Children[i].HasNet
			}
			return strings.ToLower(n.Children[i].Name) < strings.ToLower(n.Children[j].Name)
		})
		return has
	}

	for _, r := range roots {
		propagateNet(r)
	}

	sort.Slice(roots, func(i, j int) bool {
		if roots[i].HasNet != roots[j].HasNet {
			return roots[i].HasNet
		}
		if len(roots[i].Children) != len(roots[j].Children) {
			return len(roots[i].Children) > len(roots[j].Children)
		}
		return strings.ToLower(roots[i].Name) < strings.ToLower(roots[j].Name)
	})

	return roots
}
