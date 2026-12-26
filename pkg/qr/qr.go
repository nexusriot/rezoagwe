// Package qr draws a text as a QR code (ISO/IEC 18004), for a phone to read an
// invitation from a screen. It knows byte mode and error correction level M only.
package qr

import (
	"errors"
	"strings"
)

// maxVersion bounds the size. Version 20 holds 666 bytes, more than any invitation.
const maxVersion = 20

// ErrTooLong refuses a text that does not fit.
var ErrTooLong = errors.New("too long for a QR code")

// For error correction level M, by version from 1: error correction bytes per
// block, and blocks.
var (
	eccPerBlock = [maxVersion]int{10, 16, 26, 18, 24, 16, 18, 22, 22, 26, 30, 22, 22, 24, 24, 28, 28, 26, 26, 26}
	blockCount  = [maxVersion]int{1, 1, 1, 2, 2, 4, 4, 4, 5, 5, 5, 8, 9, 9, 10, 10, 11, 13, 14, 16}
)

// Code is a square of modules, true for dark. It has no margin; a reader needs one
// of four modules.
type Code [][]bool

// rawModules is how many modules of a version hold data.
func rawModules(v int) int {
	n := (16*v+128)*v + 64
	if v >= 2 {
		align := v/7 + 2
		n -= (25*align-10)*align - 55
		if v >= 7 {
			n -= 36
		}
	}
	return n
}

func dataBytes(v int) int { return rawModules(v)/8 - eccPerBlock[v-1]*blockCount[v-1] }

// Encode makes the smallest code that holds the text.
func Encode(text string) (Code, error) {
	for v := 1; v <= maxVersion; v++ {
		countBits := 8
		if v >= 10 {
			countBits = 16
		}
		if 4+countBits+8*len(text) <= 8*dataBytes(v) {
			return draw(v, withECC(v, content(text, countBits, dataBytes(v)))), nil
		}
	}
	return nil, ErrTooLong
}

func content(text string, countBits, size int) []byte {
	var bits []bool
	add := func(value, n int) {
		for i := n - 1; i >= 0; i-- {
			bits = append(bits, value>>i&1 == 1)
		}
	}
	add(4, 4) // byte mode
	add(len(text), countBits)
	for _, b := range []byte(text) {
		add(int(b), 8)
	}
	add(0, min(4, 8*size-len(bits)))
	for len(bits)%8 != 0 {
		add(0, 1)
	}
	out := make([]byte, len(bits)/8, size)
	for i, b := range bits {
		if b {
			out[i/8] |= 1 << (7 - i%8)
		}
	}
	for pad := byte(0xEC); len(out) < size; pad ^= 0xEC ^ 0x11 {
		out = append(out, pad)
	}
	return out
}

// mul multiplies in GF(256) over 0x11D.
func mul(x, y byte) byte {
	z := 0
	for i := 7; i >= 0; i-- {
		z = z<<1 ^ (z>>7)*0x11D
		z ^= int(y>>i&1) * int(x)
	}
	return byte(z)
}

func divisor(degree int) []byte {
	out := make([]byte, degree)
	out[degree-1] = 1
	root := byte(1)
	for range degree {
		for j := range out {
			out[j] = mul(out[j], root)
			if j+1 < len(out) {
				out[j] ^= out[j+1]
			}
		}
		root = mul(root, 2)
	}
	return out
}

func remainder(data, div []byte) []byte {
	out := make([]byte, len(div))
	for _, b := range data {
		factor := b ^ out[0]
		copy(out, out[1:])
		out[len(out)-1] = 0
		for i := range out {
			out[i] ^= mul(div[i], factor)
		}
	}
	return out
}

// withECC splits the data into blocks, adds their error correction, and interleaves
// them.
func withECC(v int, data []byte) []byte {
	blocks, ecc := blockCount[v-1], eccPerBlock[v-1]
	raw := rawModules(v) / 8
	short, shortLen := blocks-raw%blocks, raw/blocks-ecc
	div := divisor(ecc)
	var parts, sums [][]byte
	for i := range blocks {
		n := shortLen
		if i >= short {
			n++
		}
		parts, sums = append(parts, data[:n]), append(sums, remainder(data[:n], div))
		data = data[n:]
	}
	out := make([]byte, 0, raw)
	for i := range shortLen + 1 {
		for _, p := range parts {
			if i < len(p) {
				out = append(out, p[i])
			}
		}
	}
	for i := range ecc {
		for _, s := range sums {
			out = append(out, s[i])
		}
	}
	return out
}

type canvas struct {
	size  int
	dark  Code
	fixed Code // modules that are no data
}

func grid(n int) Code {
	c := make(Code, n)
	for i := range c {
		c[i] = make([]bool, n)
	}
	return c
}

func (c *canvas) set(x, y int, dark bool) { c.dark[y][x], c.fixed[y][x] = dark, true }

func abs(n int) int { return max(n, -n) }

func alignments(v, size int) []int {
	if v == 1 {
		return nil
	}
	n := v/7 + 2
	step := (v*8 + n*3 + 5) / (n*4 - 4) * 2
	out := make([]int, n)
	out[0] = 6
	for i, at := n-1, size-7; i > 0; i, at = i-1, at-step {
		out[i] = at
	}
	return out
}

func draw(v int, data []byte) Code {
	size := 17 + 4*v
	c := &canvas{size: size, dark: grid(size), fixed: grid(size)}
	for i := range size {
		c.set(6, i, i%2 == 0)
		c.set(i, 6, i%2 == 0)
	}
	for _, at := range [][2]int{{3, 3}, {size - 4, 3}, {3, size - 4}} {
		for dy := -4; dy <= 4; dy++ {
			for dx := -4; dx <= 4; dx++ {
				if x, y := at[0]+dx, at[1]+dy; x >= 0 && x < size && y >= 0 && y < size {
					d := max(abs(dx), abs(dy))
					c.set(x, y, d != 2 && d != 4)
				}
			}
		}
	}
	marks := alignments(v, size)
	for i, x := range marks {
		for j, y := range marks {
			if last := len(marks) - 1; i == 0 && j == 0 || i == 0 && j == last || i == last && j == 0 {
				continue // a corner
			}
			for dy := -2; dy <= 2; dy++ {
				for dx := -2; dx <= 2; dx++ {
					c.set(x+dx, y+dy, max(abs(dx), abs(dy)) != 1)
				}
			}
		}
	}
	c.format(0)
	if v >= 7 {
		rem := v
		for range 12 {
			rem = rem<<1 ^ (rem>>11)*0x1F25
		}
		bits := v<<12 | rem
		for i := range 18 {
			c.set(size-11+i%3, i/3, bits>>i&1 == 1)
			c.set(i/3, size-11+i%3, bits>>i&1 == 1)
		}
	}
	i := 0
	for right := size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for n := range size {
			y := n
			if (right+1)&2 == 0 {
				y = size - 1 - n
			}
			for x := right; x > right-2; x-- {
				if !c.fixed[y][x] && i < 8*len(data) {
					c.dark[y][x] = data[i/8]>>(7-i%8)&1 == 1
					i++
				}
			}
		}
	}
	best, least := 0, -1
	for m := range 8 {
		c.mask(m)
		c.format(m)
		if p := c.penalty(); least < 0 || p < least {
			best, least = m, p
		}
		c.mask(m) // a second time undoes it
	}
	c.mask(best)
	c.format(best)
	return c.dark
}

func (c *canvas) format(mask int) {
	rem := mask // level M is 0
	for range 10 {
		rem = rem<<1 ^ (rem>>9)*0x537
	}
	bits := (mask<<10 | rem) ^ 0x5412
	bit := func(i int) bool { return bits>>i&1 == 1 }
	for i := range 6 {
		c.set(8, i, bit(i))
	}
	c.set(8, 7, bit(6))
	c.set(8, 8, bit(7))
	c.set(7, 8, bit(8))
	for i := 9; i < 15; i++ {
		c.set(14-i, 8, bit(i))
	}
	for i := range 8 {
		c.set(c.size-1-i, 8, bit(i))
	}
	for i := 8; i < 15; i++ {
		c.set(8, c.size-15+i, bit(i))
	}
	c.set(8, c.size-8, true)
}

func (c *canvas) mask(m int) {
	for y := range c.size {
		for x := range c.size {
			var flip bool
			switch m {
			case 0:
				flip = (x+y)%2 == 0
			case 1:
				flip = y%2 == 0
			case 2:
				flip = x%3 == 0
			case 3:
				flip = (x+y)%3 == 0
			case 4:
				flip = (x/3+y/2)%2 == 0
			case 5:
				flip = x*y%2+x*y%3 == 0
			case 6:
				flip = (x*y%2+x*y%3)%2 == 0
			case 7:
				flip = ((x+y)%2+x*y%3)%2 == 0
			}
			if flip && !c.fixed[y][x] {
				c.dark[y][x] = !c.dark[y][x]
			}
		}
	}
}

// penalty says how hard the code is to read.
func (c *canvas) penalty() int {
	total, dark := 0, 0
	for _, at := range []func(a, b int) bool{
		func(y, x int) bool { return c.dark[y][x] },
		func(x, y int) bool { return c.dark[y][x] },
	} {
		for a := range c.size {
			run := 0
			for b := range c.size {
				if b > 0 && at(a, b) == at(a, b-1) {
					run++
				} else {
					run = 1
				}
				if run == 5 {
					total += 3
				} else if run > 5 {
					total++
				}
				// 1011101 with four light modules on a side looks like a corner.
				if b+7 <= c.size && at(a, b) && !at(a, b+1) && at(a, b+2) && at(a, b+3) && at(a, b+4) && !at(a, b+5) && at(a, b+6) {
					light := func(from int) bool {
						for i := from; i < from+4; i++ {
							if i >= 0 && i < c.size && at(a, i) {
								return false
							}
						}
						return true
					}
					if light(b - 4) {
						total += 40
					}
					if light(b + 7) {
						total += 40
					}
				}
			}
		}
	}
	for y := range c.size {
		for x := range c.size {
			if c.dark[y][x] {
				dark++
			}
			if x > 0 && y > 0 && c.dark[y][x] == c.dark[y-1][x] && c.dark[y][x] == c.dark[y][x-1] && c.dark[y][x] == c.dark[y-1][x-1] {
				total += 3
			}
		}
	}
	all := c.size * c.size
	return total + 10*((abs(20*dark-10*all)+all-1)/all-1)
}

// Rows are the lines of the code, with # for dark and . for light.
func (c Code) Rows() []string {
	out := make([]string, len(c))
	for y, row := range c {
		var b strings.Builder
		for _, dark := range row {
			if dark {
				b.WriteByte('#')
			} else {
				b.WriteByte('.')
			}
		}
		out[y] = b.String()
	}
	return out
}

// Terminal draws the code in half blocks with its margin, dark on light whatever
// the colours of the terminal.
func (c Code) Terminal() string {
	const margin = 4
	at := func(x, y int) bool {
		x, y = x-margin, y-margin
		return y >= 0 && y < len(c) && x >= 0 && x < len(c) && c[y][x]
	}
	var b strings.Builder
	for y := 0; y < len(c)+2*margin; y += 2 {
		b.WriteString("\x1b[30;107m")
		for x := range len(c) + 2*margin {
			switch top, bottom := at(x, y), at(x, y+1); {
			case top && bottom:
				b.WriteString("█")
			case top:
				b.WriteString("▀")
			case bottom:
				b.WriteString("▄")
			default:
				b.WriteString(" ")
			}
		}
		b.WriteString("\x1b[0m\n")
	}
	return b.String()
}
