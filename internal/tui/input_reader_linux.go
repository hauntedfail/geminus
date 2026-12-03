//go:build linux

package tui

import (
	"syscall"
	"unsafe"
)

func selectRead2(fd1, fd2 int) (ready1, ready2 bool, err error) {
	if fd1 < 0 || fd2 < 0 || fd1 >= 1024 || fd2 >= 1024 {
		return true, false, nil
	}
	wordBits := int(unsafe.Sizeof(syscall.FdSet{}.Bits[0])) * 8
	for {
		var rset syscall.FdSet
		rset.Bits[fd1/wordBits] |= 1 << (uint(fd1) % uint(wordBits))
		rset.Bits[fd2/wordBits] |= 1 << (uint(fd2) % uint(wordBits))
		nfds := fd1
		if fd2 > nfds {
			nfds = fd2
		}
		_, err = syscall.Select(nfds+1, &rset, nil, nil, nil)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return false, false, err
		}
		ready1 = rset.Bits[fd1/wordBits]&(1<<(uint(fd1)%uint(wordBits))) != 0
		ready2 = rset.Bits[fd2/wordBits]&(1<<(uint(fd2)%uint(wordBits))) != 0
		return ready1, ready2, nil
	}
}
