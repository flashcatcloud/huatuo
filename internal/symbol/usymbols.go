// Copyright 2025-2026 The HuaTuo Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package symbol

import (
	"context"
	"debug/elf"
	"debug/gosym"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/process"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/utils/fileutil"
)

type executableCache struct {
	sections   sections
	symbols    elfSymbolCache
	typ        elf.Type
	loadOffset uint64 // ELF virtual address corresponding to file offset zero
}

type elfSymbolCache struct {
	mu            sync.Mutex
	closed        bool
	large         *compactELF
	triedLarge    bool
	state         *elfSymbolParseState
	namesByELFPC  map[uint64]string
	goTable       *gosym.Table
	goTableLoaded bool
}

type processELF struct {
	cacheKey cacheKey
	path     string
}

type cacheKey struct {
	inode    uint64 //nolint:unused // used implicitly via map key equality; never accessed by name
	mountKey string
}

// UsymResolver resolves user-space stack addresses to symbol names across pids.
// It is safe for concurrent use; outer cache maps are protected by mu, slow
// /proc and ELF loading is serialized per PID without holding mu, and each
// elfSymbolCache serializes its own symbol table updates and close lifecycle.
type UsymResolver struct {
	mu              sync.RWMutex
	closed          bool
	exeCache        map[cacheKey]*executableCache
	processes       map[uint32]processELF
	libCaches       map[cacheKey]*elfSymbolCache
	libKeys         map[string]cacheKey // libpath → cachekey
	procmaps        map[uint32]sections
	pidLocks        map[uint32]*sync.Mutex
	namesMu         sync.RWMutex
	names           map[string]string
	elfSymbolLimits ELFSymbolLimits
}

// UsymResolverOption configures a UsymResolver.
type UsymResolverOption func(*UsymResolver)

// WithELFSymbolLimits configures per-ELF symbol parsing limits.
func WithELFSymbolLimits(limits ELFSymbolLimits) UsymResolverOption {
	return func(r *UsymResolver) {
		r.elfSymbolLimits = limits
	}
}

// NewUsymResolver creates a UsymResolver with shared caches across pids.
func NewUsymResolver(options ...UsymResolverOption) *UsymResolver {
	r := &UsymResolver{
		exeCache:        make(map[cacheKey]*executableCache),
		processes:       make(map[uint32]processELF),
		libCaches:       make(map[cacheKey]*elfSymbolCache),
		libKeys:         make(map[string]cacheKey),
		procmaps:        make(map[uint32]sections),
		pidLocks:        make(map[uint32]*sync.Mutex),
		names:           make(map[string]string),
		elfSymbolLimits: DefaultELFSymbolLimits(),
	}
	for _, option := range options {
		option(r)
	}
	return r
}

func (r *UsymResolver) pidLock(pid uint32) *sync.Mutex {
	r.mu.RLock()
	lock, ok := r.pidLocks[pid]
	r.mu.RUnlock()
	if ok {
		return lock
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pidLocks == nil {
		r.pidLocks = make(map[uint32]*sync.Mutex)
	}
	if lock, ok = r.pidLocks[pid]; ok {
		return lock
	}
	lock = &sync.Mutex{}
	r.pidLocks[pid] = lock
	return lock
}

// UsymStackBytes resolves user-space stack addresses into byte frames (innermost first).
func (r *UsymResolver) UsymStackBytes(pid uint32, ustack []uint64, ustackSize int) [][]byte {
	return r.resolveUserStack(pid, ustack, ustackSize, outTypeBytes, false).bytes
}

// UsymStackStrs resolves user-space stack addresses into string frames (innermost first).
func (r *UsymResolver) UsymStackStrs(pid uint32, ustack []uint64, ustackSize int) []string {
	return r.resolveUserStack(pid, ustack, ustackSize, outTypeString, false).strings
}

// UsymStackBytesReversed resolves user-space stack addresses into byte frames (outermost first).
func (r *UsymResolver) UsymStackBytesReversed(pid uint32, ustack []uint64, ustackSize int) [][]byte {
	return r.resolveUserStack(pid, ustack, ustackSize, outTypeBytes, true).bytes
}

// UsymStackStrsReversed resolves user-space stack addresses into string frames (outermost first).
func (r *UsymResolver) UsymStackStrsReversed(pid uint32, ustack []uint64, ustackSize int) []string {
	return r.resolveUserStack(pid, ustack, ustackSize, outTypeString, true).strings
}

func (r *UsymResolver) resolveUserStack(pid uint32, stack []uint64, stackSize int, out outType, reversed bool) stackFrames {
	limit := min(stackSize, len(stack))
	valid := limit
	for index, addr := range stack[:limit] {
		if addr == 0 {
			valid = index
			break
		}
	}
	names := r.resolveAddrs(pid, stack[:valid])
	frames := stackFrames{}
	if out == outTypeBytes {
		frames.bytes = make([][]byte, 0, len(names))
		for _, name := range names {
			frames.bytes = append(frames.bytes, []byte(name))
		}
	} else {
		frames.strings = names
	}

	if reversed {
		if out == outTypeBytes {
			slices.Reverse(frames.bytes)
		} else {
			slices.Reverse(frames.strings)
		}
	}
	return frames
}

func (r *UsymResolver) resolveAddr(pid uint32, addr uint64) string {
	return r.resolveAddrs(pid, []uint64{addr})[0]
}

type pendingELFPCs struct {
	path     string
	cache    *elfSymbolCache
	pcs      []uint64
	indices  []int
	failures []string
}

func (r *UsymResolver) resolveAddrs(pid uint32, addrs []uint64) []string {
	result := slices.Repeat([]string{failFrame("elf-load-fail", "")}, len(addrs))
	cache, path, err := r.loadElfCachesWithPath(pid)
	if err != nil {
		return result
	}

	var procMaps sections
	var procMapsLoaded bool
	var procMapsErr error
	getProcMaps := func() (sections, error) {
		if !procMapsLoaded {
			procMaps, procMapsErr = r.loadProcMapsSections(pid)
			procMapsLoaded = true
		}
		return procMaps, procMapsErr
	}

	groups := make(map[string]*pendingELFPCs)
	module := strings.TrimPrefix(path, procfs.Path(fmt.Sprintf("%d/root", pid)))
	for index, addr := range addrs {
		if cache.typ == elf.ET_DYN && module != "" {
			if maps, mapErr := getProcMaps(); mapErr == nil {
				if m := maps.find(addr); m != nil && m.Pathname == module {
					baseAddr := uint64(m.StartAddr) - uint64(m.Offset)
					addPendingELFPC(groups, path, &cache.symbols, addr-baseAddr+cache.loadOffset, index, failFrame("elf-no-sym", ""))
					continue
				}
			}
		}
		if cache.sections.find(addr) != nil {
			addPendingELFPC(groups, path, &cache.symbols, addr, index, failFrame("elf-no-sym", ""))
			continue
		}

		maps, mapErr := getProcMaps()
		if mapErr != nil {
			result[index] = failFrame("procmap-fail", "")
			continue
		}
		m := maps.find(addr)
		if m == nil {
			result[index] = failFrame("proc-unmapped", "")
			continue
		}
		if !isLibPath(m.Pathname) {
			result[index] = failFrame("non-lib", m.Pathname)
			continue
		}

		rootDir := procfs.Path(fmt.Sprintf("%d/root", pid))
		libPath := filepath.Join(rootDir, m.Pathname)

		libCache, loadErr := r.loadLibCache(pid, libPath)
		if loadErr != nil {
			result[index] = failFrame("lib-load-fail", m.Pathname)
			continue
		}
		baseAddr := uint64(m.StartAddr) - uint64(m.Offset)
		addPendingELFPC(groups, libPath, libCache, addr-baseAddr, index, failFrame("lib-no-sym", m.Pathname))
	}

	for _, group := range groups {
		names, err := r.resolveELFPCs(group.path, group.cache, group.pcs)
		if err != nil {
			log.Debugf("symbol: resolve ELF PCs for %q: %v", group.path, err)
		}
		r.fillELFFrames(result, group, names)
	}
	return result
}

func addPendingELFPC(groups map[string]*pendingELFPCs, path string, cache *elfSymbolCache, pc uint64, index int, failure string) {
	group := groups[path]
	if group == nil {
		group = &pendingELFPCs{path: path, cache: cache}
		groups[path] = group
	}
	group.pcs = append(group.pcs, pc)
	group.indices = append(group.indices, index)
	group.failures = append(group.failures, failure)
}

func (r *UsymResolver) fillELFFrames(result []string, group *pendingELFPCs, names map[uint64]string) {
	for offset, pc := range group.pcs {
		name := names[pc]
		if name == "" {
			name = group.failures[offset]
		} else {
			name = r.displayName(name)
		}
		result[group.indices[offset]] = name
	}
}

func (r *UsymResolver) displayName(name string) string {
	r.namesMu.RLock()
	display, ok := r.names[name]
	r.namesMu.RUnlock()
	if ok {
		return display
	}
	display = demangleSymbolName(name)
	r.namesMu.Lock()
	if r.names == nil {
		r.names = make(map[string]string)
	}
	r.names[name] = display
	r.namesMu.Unlock()
	return display
}

func (r *UsymResolver) resolveELFPCs(path string, cache *elfSymbolCache, pcs []uint64) (map[uint64]string, error) {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	result := make(map[uint64]string, len(pcs))
	for _, pc := range pcs {
		if name := cache.namesByELFPC[pc]; name != "" {
			result[pc] = name
		}
	}
	unresolved := unresolvedELFPCs(pcs, result)
	if len(unresolved) == 0 || cache.closed {
		return result, nil
	}
	f, err := elf.Open(path)
	if err != nil {
		return result, fmt.Errorf("open ELF %q: %w", path, err)
	}
	defer f.Close()
	if cache.state == nil {
		cache.state = newELFSymbolParseState(r.elfSymbolLimits)
	}
	var syms symbols
	if cache.large == nil {
		syms, err = elfSymbolsForPCsWithState(f, unresolved, cache.state)
		if errors.Is(err, errELFSymbolLimit) && !cache.triedLarge && r.elfSymbolLimits == DefaultELFSymbolLimits() {
			cache.triedLarge = true
			owned, openErr := elf.Open(path)
			if openErr == nil {
				cache.large = newELFIndex(owned)
				if cache.large == nil {
					owned.Close()
				}
			}
		}
	}
	if cache.large != nil {
		for _, pc := range unresolved {
			if name := cache.large.resolve(pc); name != "" {
				result[pc] = name
			}
		}
	}
	if cache.namesByELFPC == nil {
		cache.namesByELFPC = make(map[uint64]string)
	}
	for _, sym := range syms {
		result[sym.Addr] = sym.Name
		// Full caches still return this batch's results, but retain neither
		// misses nor additional entries beyond the per-ELF symbol budget.
		if sym.Name != "" && uint64(len(cache.namesByELFPC)) < r.elfSymbolLimits.MaxSymbolAndCacheCount {
			cache.namesByELFPC[sym.Addr] = sym.Name
		}
	}
	// PCs have already been relocated to ELF addresses for both PIE and libraries.
	// Keep ELF matches authoritative; Go metadata only fills unresolved frames.
	missing := unresolvedELFPCs(pcs, result)
	if len(missing) != 0 {
		if !cache.goTableLoaded {
			cache.goTableLoaded = true
			var goErr error
			cache.goTable, goErr = ReadGoTable(context.Background(), f)
			if goErr != nil {
				log.Debugf("symbol: read Go metadata for %q: %v", path, goErr)
			}
		}
		if cache.goTable != nil {
			for _, pc := range missing {
				if fn := cache.goTable.PCToFunc(pc); fn != nil {
					result[pc] = fn.Name
					if uint64(len(cache.namesByELFPC)) < r.elfSymbolLimits.MaxSymbolAndCacheCount {
						cache.namesByELFPC[pc] = fn.Name
					}
				}
			}
		}
	}
	return result, err
}

func unresolvedELFPCs(pcs []uint64, cached map[uint64]string) []uint64 {
	result := make([]uint64, 0, len(pcs))
	seen := make(map[uint64]struct{}, len(pcs))
	for _, pc := range pcs {
		if cached[pc] != "" {
			continue
		}
		if _, ok := seen[pc]; !ok {
			seen[pc] = struct{}{}
			result = append(result, pc)
		}
	}
	return result
}

func (r *UsymResolver) loadElfCaches(pid uint32) (*executableCache, error) {
	cache, _, err := r.loadElfCachesWithPath(pid)
	return cache, err
}

func (r *UsymResolver) loadElfCachesWithPath(pid uint32) (*executableCache, string, error) {
	r.mu.RLock()
	if r.closed {
		r.mu.RUnlock()
		return nil, "", errors.New("usym resolver closed")
	}
	if proc, ok := r.processes[pid]; ok {
		if cache, ok := r.exeCache[proc.cacheKey]; ok {
			r.mu.RUnlock()
			return cache, proc.path, nil
		}
	}
	r.mu.RUnlock()

	pidMu := r.pidLock(pid)
	pidMu.Lock()
	defer pidMu.Unlock()

	r.mu.RLock()
	if r.closed {
		r.mu.RUnlock()
		return nil, "", errors.New("usym resolver closed")
	}
	if proc, ok := r.processes[pid]; ok {
		if cache, ok := r.exeCache[proc.cacheKey]; ok {
			r.mu.RUnlock()
			return cache, proc.path, nil
		}
	}
	r.mu.RUnlock()

	path, err := r.exePath(pid)
	if err != nil {
		return nil, "", err
	}

	key, err := r.exeCacheKey(pid, path)
	if err != nil {
		return nil, "", err
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, "", errors.New("usym resolver closed")
	}
	if cache, ok := r.exeCache[key]; ok {
		r.processes[pid] = processELF{cacheKey: key, path: path}
		r.mu.Unlock()
		return cache, path, nil
	}
	r.mu.Unlock()

	f, err := elf.Open(path)
	if err != nil {
		return nil, "", fmt.Errorf("elf.Open %q: %w", path, err)
	}
	defer f.Close()

	secs := make(sections, 0, len(f.Sections))
	for _, s := range f.Sections {
		secs = append(secs, &procfs.ProcMap{
			StartAddr: uintptr(s.Addr),
			EndAddr:   uintptr(s.Addr + s.Size),
			Pathname:  s.Name,
		})
	}
	secs.sort()

	cache := &executableCache{
		sections: secs,
		typ:      f.Type,
		symbols:  elfSymbolCache{state: newELFSymbolParseState(r.elfSymbolLimits)},
	}
	// Go PIEs can start their PT_LOAD segments at a non-zero virtual address.
	// /proc maps offsets are file offsets, so subtracting the mapping base
	// alone does not recover the link-time PC expected by either symbol table.
	for _, prog := range f.Progs {
		if prog.Type == elf.PT_LOAD && prog.Vaddr >= prog.Off {
			cache.loadOffset = prog.Vaddr - prog.Off
			break
		}
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, "", errors.New("usym resolver closed")
	}
	if existing, ok := r.exeCache[key]; ok {
		cache = existing
	} else {
		r.exeCache[key] = cache
	}
	r.processes[pid] = processELF{cacheKey: key, path: path}
	r.mu.Unlock()
	return cache, path, nil
}

func (r *UsymResolver) loadProcMaps(pid uint32) error {
	_, err := r.loadProcMapsSections(pid)
	return err
}

func (r *UsymResolver) loadProcMapsSections(pid uint32) (sections, error) {
	r.mu.RLock()
	if maps, ok := r.procmaps[pid]; ok {
		r.mu.RUnlock()
		return maps, nil
	}
	r.mu.RUnlock()

	pidMu := r.pidLock(pid)
	pidMu.Lock()
	defer pidMu.Unlock()

	r.mu.RLock()
	if maps, ok := r.procmaps[pid]; ok {
		r.mu.RUnlock()
		return maps, nil
	}
	r.mu.RUnlock()

	maps, err := parseMaps(pid)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.procmaps[pid] = maps
	r.mu.Unlock()
	return maps, nil
}

func (r *UsymResolver) loadLibCache(pid uint32, libPath string) (*elfSymbolCache, error) {
	r.mu.RLock()
	if r.closed {
		r.mu.RUnlock()
		return nil, errors.New("usym resolver closed")
	}
	if key, ok := r.libKeys[libPath]; ok {
		if cache, ok := r.libCaches[key]; ok {
			r.mu.RUnlock()
			return cache, nil
		}
	}
	r.mu.RUnlock()

	pidMu := r.pidLock(pid)
	pidMu.Lock()
	defer pidMu.Unlock()

	r.mu.RLock()
	if r.closed {
		r.mu.RUnlock()
		return nil, errors.New("usym resolver closed")
	}
	if key, ok := r.libKeys[libPath]; ok {
		if cache, ok := r.libCaches[key]; ok {
			r.mu.RUnlock()
			return cache, nil
		}
	}
	r.mu.RUnlock()

	key, err := r.libCacheKey(pid, libPath)
	if err != nil {
		return nil, err
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, errors.New("usym resolver closed")
	}
	if cache, ok := r.libCaches[key]; ok {
		r.libKeys[libPath] = key
		r.mu.Unlock()
		return cache, nil
	}
	r.mu.Unlock()

	f, err := elf.Open(libPath)
	if err != nil {
		return nil, fmt.Errorf("elf.Open %q: %w", libPath, err)
	}
	_ = f.Close()

	cache := &elfSymbolCache{state: newELFSymbolParseState(r.elfSymbolLimits)}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, errors.New("usym resolver closed")
	}
	if existing, ok := r.libCaches[key]; ok {
		cache = existing
	} else {
		r.libCaches[key] = cache
	}
	r.libKeys[libPath] = key
	r.mu.Unlock()
	return cache, nil
}

func (r *UsymResolver) exePath(pid uint32) (string, error) {
	proc, err := procfs.NewProc(int(pid))
	if err != nil {
		return "", fmt.Errorf("procfs.NewProc %d: %w", pid, err)
	}
	bin, err := proc.Executable()
	if err != nil {
		return "", fmt.Errorf("proc.Executable %d: %w", pid, err)
	}
	rootDir := procfs.Path(fmt.Sprintf("%d/root", pid))
	return filepath.Join(rootDir, bin), nil
}

func (r *UsymResolver) exeCacheKey(pid uint32, path string) (cacheKey, error) {
	inode, err := fileutil.StatInode(path)
	if err != nil {
		return cacheKey{}, fmt.Errorf("stat %q: %w", path, err)
	}

	mountKey, err := r.mountKeyForPID(pid, path)
	if err != nil {
		return cacheKey{}, err
	}

	return cacheKey{inode: inode, mountKey: mountKey}, nil
}

func (r *UsymResolver) libCacheKey(pid uint32, libPath string) (cacheKey, error) {
	inode, err := fileutil.StatInode(libPath)
	if err != nil {
		return cacheKey{}, fmt.Errorf("stat %q: %w", libPath, err)
	}

	mountKey, err := r.mountKeyForPID(pid, libPath)
	if err != nil {
		return cacheKey{}, err
	}

	return cacheKey{inode: inode, mountKey: mountKey}, nil
}

func (r *UsymResolver) mountKeyForPID(pid uint32, hostPath string) (string, error) {
	xfsMounts, err := getXfsMounts()
	if err != nil {
		return "", err
	}
	if len(xfsMounts) < 2 {
		return "", nil
	}

	inContainer, err := process.IsInContainer(int(pid))
	if err != nil {
		return "", err
	}
	if !inContainer {
		return matchXfsMount(hostPath, xfsMounts)
	}

	r.mu.RLock()
	proc, ok := r.processes[pid]
	r.mu.RUnlock()
	if ok {
		return proc.cacheKey.mountKey, nil
	}
	lowerDir, err := lowerDirFromMountInfo(pid)
	if err != nil {
		return "", err
	}
	return matchXfsMount(lowerDir, xfsMounts)
}

// Close releases descriptors used to read sampled names in large binaries.
// It is safe to call concurrently with Resolve and is idempotent.
func (r *UsymResolver) Close() {
	r.mu.Lock()
	r.closed = true
	caches := make([]*elfSymbolCache, 0, len(r.exeCache)+len(r.libCaches))
	for _, c := range r.exeCache {
		caches = append(caches, &c.symbols)
	}
	for _, c := range r.libCaches {
		caches = append(caches, c)
	}
	r.mu.Unlock()

	for _, c := range caches {
		c.mu.Lock()
		c.closed = true
		if c.large != nil {
			_ = c.large.file.Close()
			c.large = nil
		}
		c.mu.Unlock()
	}
}
