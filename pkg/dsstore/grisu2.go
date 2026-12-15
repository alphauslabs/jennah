package dsstore

// Grisu2, ported from the dtoa implementation in nlohmann/json
// (single_include/nlohmann/json.hpp, namespace dtoa_impl, v3.11.3), itself an
// implementation of Florian Loitsch, "Printing Floating-Point Numbers Quickly
// and Accurately with Integers" (PLDI 2010).
//
// It is ported rather than replaced with strconv because the point is to
// reproduce Spanner's rendering exactly, including the doubles for which Grisu2
// does not find the shortest form. See spannerJSON.
//
// The original is licensed as follows:
//
//	SPDX-FileCopyrightText: 2013-2023 Niels Lohmann <https://nlohmann.me>
//	SPDX-License-Identifier: MIT
//
//	Permission is hereby granted, free of charge, to any person obtaining a copy
//	of this software and associated documentation files (the "Software"), to deal
//	in the Software without restriction, including without limitation the rights
//	to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
//	copies of the Software, and to permit persons to whom the Software is
//	furnished to do so, subject to the following conditions:
//
//	The above copyright notice and this permission notice shall be included in
//	all copies or substantial portions of the Software.
//
//	THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
//	IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
//	FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
//	AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
//	LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
//	OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
//	SOFTWARE.

import (
	"math"
	"math/bits"
)

type diyfp struct {
	f uint64
	e int
}

func (x diyfp) sub(y diyfp) diyfp { return diyfp{x.f - y.f, x.e} }

func (x diyfp) mul(y diyfp) diyfp {
	hi, lo := bits.Mul64(x.f, y.f)
	// round, ties up: add the highest bit of lo.
	hi += lo >> 63
	return diyfp{hi, x.e + y.e + 64}
}

func normalize(x diyfp) diyfp {
	n := bits.LeadingZeros64(x.f)
	return diyfp{x.f << n, x.e - n}
}

func normalizeTo(x diyfp, e int) diyfp { return diyfp{x.f << (x.e - e), e} }

type cachedPower struct {
	f uint64
	e int
	k int
}

var cachedPowers = [...]cachedPower{
	{0xAB70FE17C79AC6CA, -1060, -300},
	{0xFF77B1FCBEBCDC4F, -1034, -292},
	{0xBE5691EF416BD60C, -1007, -284},
	{0x8DD01FAD907FFC3C, -980, -276},
	{0xD3515C2831559A83, -954, -268},
	{0x9D71AC8FADA6C9B5, -927, -260},
	{0xEA9C227723EE8BCB, -901, -252},
	{0xAECC49914078536D, -874, -244},
	{0x823C12795DB6CE57, -847, -236},
	{0xC21094364DFB5637, -821, -228},
	{0x9096EA6F3848984F, -794, -220},
	{0xD77485CB25823AC7, -768, -212},
	{0xA086CFCD97BF97F4, -741, -204},
	{0xEF340A98172AACE5, -715, -196},
	{0xB23867FB2A35B28E, -688, -188},
	{0x84C8D4DFD2C63F3B, -661, -180},
	{0xC5DD44271AD3CDBA, -635, -172},
	{0x936B9FCEBB25C996, -608, -164},
	{0xDBAC6C247D62A584, -582, -156},
	{0xA3AB66580D5FDAF6, -555, -148},
	{0xF3E2F893DEC3F126, -529, -140},
	{0xB5B5ADA8AAFF80B8, -502, -132},
	{0x87625F056C7C4A8B, -475, -124},
	{0xC9BCFF6034C13053, -449, -116},
	{0x964E858C91BA2655, -422, -108},
	{0xDFF9772470297EBD, -396, -100},
	{0xA6DFBD9FB8E5B88F, -369, -92},
	{0xF8A95FCF88747D94, -343, -84},
	{0xB94470938FA89BCF, -316, -76},
	{0x8A08F0F8BF0F156B, -289, -68},
	{0xCDB02555653131B6, -263, -60},
	{0x993FE2C6D07B7FAC, -236, -52},
	{0xE45C10C42A2B3B06, -210, -44},
	{0xAA242499697392D3, -183, -36},
	{0xFD87B5F28300CA0E, -157, -28},
	{0xBCE5086492111AEB, -130, -20},
	{0x8CBCCC096F5088CC, -103, -12},
	{0xD1B71758E219652C, -77, -4},
	{0x9C40000000000000, -50, 4},
	{0xE8D4A51000000000, -24, 12},
	{0xAD78EBC5AC620000, 3, 20},
	{0x813F3978F8940984, 30, 28},
	{0xC097CE7BC90715B3, 56, 36},
	{0x8F7E32CE7BEA5C70, 83, 44},
	{0xD5D238A4ABE98068, 109, 52},
	{0x9F4F2726179A2245, 136, 60},
	{0xED63A231D4C4FB27, 162, 68},
	{0xB0DE65388CC8ADA8, 189, 76},
	{0x83C7088E1AAB65DB, 216, 84},
	{0xC45D1DF942711D9A, 242, 92},
	{0x924D692CA61BE758, 269, 100},
	{0xDA01EE641A708DEA, 295, 108},
	{0xA26DA3999AEF774A, 322, 116},
	{0xF209787BB47D6B85, 348, 124},
	{0xB454E4A179DD1877, 375, 132},
	{0x865B86925B9BC5C2, 402, 140},
	{0xC83553C5C8965D3D, 428, 148},
	{0x952AB45CFA97A0B3, 455, 156},
	{0xDE469FBD99A05FE3, 481, 164},
	{0xA59BC234DB398C25, 508, 172},
	{0xF6C69A72A3989F5C, 534, 180},
	{0xB7DCBF5354E9BECE, 561, 188},
	{0x88FCF317F22241E2, 588, 196},
	{0xCC20CE9BD35C78A5, 614, 204},
	{0x98165AF37B2153DF, 641, 212},
	{0xE2A0B5DC971F303A, 667, 220},
	{0xA8D9D1535CE3B396, 694, 228},
	{0xFB9B7CD9A4A7443C, 720, 236},
	{0xBB764C4CA7A44410, 747, 244},
	{0x8BAB8EEFB6409C1A, 774, 252},
	{0xD01FEF10A657842C, 800, 260},
	{0x9B10A4E5E9913129, 827, 268},
	{0xE7109BFBA19C0C9D, 853, 276},
	{0xAC2820D9623BF429, 880, 284},
	{0x80444B5E7AA7CF85, 907, 292},
	{0xBF21E44003ACDD2D, 933, 300},
	{0x8E679C2F5E44FF8F, 960, 308},
	{0xD433179D9C8CB841, 986, 316},
	{0x9E19DB92B4E31BA9, 1013, 324},
}

func cachedPowerFor(e int) cachedPower {
	const alpha, minDecExp, step = -60, -300, 8
	f := alpha - e - 1
	k := (f * 78913) / (1 << 18)
	if f > 0 {
		k++
	}
	return cachedPowers[(-minDecExp+k+(step-1))/step]
}

func largestPow10(n uint32) (int, uint32) {
	p := uint32(1)
	k := 1
	for k < 10 && n >= p*10 {
		p *= 10
		k++
	}
	return k, p
}

func grisu2Round(buf []byte, dist, delta, rest, tenK uint64) {
	for rest < dist && delta-rest >= tenK && (rest+tenK < dist || dist-rest > rest+tenK-dist) {
		buf[len(buf)-1]--
		rest += tenK
	}
}

func grisu2DigitGen(mMinus, w, mPlus diyfp) ([]byte, int) {
	buf := make([]byte, 0, 17)
	exp := 0
	delta := mPlus.sub(mMinus).f
	dist := mPlus.sub(w).f
	oneE := uint(-mPlus.e)
	oneF := uint64(1) << oneE
	p1 := uint32(mPlus.f >> oneE)
	p2 := mPlus.f & (oneF - 1)
	n, pow10 := largestPow10(p1)
	for n > 0 {
		d := p1 / pow10
		r := p1 % pow10
		buf = append(buf, byte('0'+d))
		p1 = r
		n--
		rest := uint64(p1)<<oneE + p2
		if rest <= delta {
			exp += n
			grisu2Round(buf, dist, delta, rest, uint64(pow10)<<oneE)
			return buf, exp
		}
		pow10 /= 10
	}
	m := 0
	for {
		p2 *= 10
		d := p2 >> oneE
		r := p2 & (oneF - 1)
		buf = append(buf, byte('0'+d))
		p2 = r
		m++
		delta *= 10
		dist *= 10
		if p2 <= delta {
			break
		}
	}
	exp -= m
	grisu2Round(buf, dist, delta, p2, oneF)
	return buf, exp
}

// grisu2 returns the digits and decimal exponent of v, v = digits * 10^exp,
// for finite v > 0.
func grisu2(v float64) ([]byte, int) {
	b := math.Float64bits(v)
	E := b >> 52
	F := b & (1<<52 - 1)
	var w diyfp
	if E == 0 {
		w = diyfp{F, 1 - 1075}
	} else {
		w = diyfp{F + 1<<52, int(E) - 1075}
	}
	lowerCloser := F == 0 && E > 1
	mPlus := diyfp{2*w.f + 1, w.e - 1}
	var mMinus diyfp
	if lowerCloser {
		mMinus = diyfp{4*w.f - 1, w.e - 2}
	} else {
		mMinus = diyfp{2*w.f - 1, w.e - 1}
	}
	wPlus := normalize(mPlus)
	wMinus := normalizeTo(mMinus, wPlus.e)
	wn := normalize(w)

	c := cachedPowerFor(wPlus.e)
	cm := diyfp{c.f, c.e}
	ww := wn.mul(cm)
	wm := wMinus.mul(cm)
	wp := wPlus.mul(cm)
	digits, exp := grisu2DigitGen(diyfp{wm.f + 1, wm.e}, ww, diyfp{wp.f - 1, wp.e})
	return digits, exp + -c.k
}
