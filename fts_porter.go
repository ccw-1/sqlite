package sqlite

// ftsStemPorter applies the 1980 Porter stemming algorithm to a lower case
// word, matching the full text porter tokenizer. Bytes outside a-z are treated
// as consonants, so a word containing other letters is generally left alone.
func ftsStemPorter(word string) string {
	if len(word) <= 2 {
		return word
	}
	p := &porterStemmer{b: []byte(word)}
	p.k = len(p.b) - 1
	p.step1ab()
	if p.k > 0 {
		p.step1c()
		p.step2()
		p.step3()
		p.step4()
		p.step5()
	}
	return string(p.b[:p.k+1])
}

type porterStemmer struct {
	b []byte
	k int
	j int
}

func (p *porterStemmer) cons(i int) bool {
	switch p.b[i] {
	case 'a', 'e', 'i', 'o', 'u':
		return false
	case 'y':
		if i == 0 {
			return true
		}
		return !p.cons(i - 1)
	}
	return true
}

// m counts the number of vowel-consonant sequences in b[0..j].
func (p *porterStemmer) m() int {
	n := 0
	i := 0
	for {
		if i > p.j {
			return n
		}
		if !p.cons(i) {
			break
		}
		i++
	}
	i++
	for {
		for {
			if i > p.j {
				return n
			}
			if p.cons(i) {
				break
			}
			i++
		}
		i++
		n++
		for {
			if i > p.j {
				return n
			}
			if !p.cons(i) {
				break
			}
			i++
		}
		i++
	}
}

func (p *porterStemmer) vowelinstem() bool {
	for i := 0; i <= p.j; i++ {
		if !p.cons(i) {
			return true
		}
	}
	return false
}

func (p *porterStemmer) doublec(j int) bool {
	if j < 1 {
		return false
	}
	if p.b[j] != p.b[j-1] {
		return false
	}
	return p.cons(j)
}

func (p *porterStemmer) cvc(i int) bool {
	if i < 2 || !p.cons(i) || p.cons(i-1) || !p.cons(i-2) {
		return false
	}
	switch p.b[i] {
	case 'w', 'x', 'y':
		return false
	}
	return true
}

func (p *porterStemmer) ends(s string) bool {
	n := len(s)
	if n == 0 || n > p.k+1 {
		return false
	}
	if string(p.b[p.k-n+1:p.k+1]) != s {
		return false
	}
	p.j = p.k - n
	return true
}

func (p *porterStemmer) setto(s string) {
	p.b = append(p.b[:p.j+1], s...)
	p.k = p.j + len(s)
}

func (p *porterStemmer) r(s string) {
	if p.m() > 0 {
		p.setto(s)
	}
}

func (p *porterStemmer) step1ab() {
	if p.b[p.k] == 's' {
		if p.ends("sses") {
			p.k -= 2
		} else if p.ends("ies") {
			p.setto("i")
		} else if p.b[p.k-1] != 's' {
			p.k--
		}
	}
	if p.ends("eed") {
		if p.m() > 0 {
			p.k--
		}
	} else if (p.ends("ed") || p.ends("ing")) && p.vowelinstem() {
		p.k = p.j
		if p.ends("at") {
			p.setto("ate")
		} else if p.ends("bl") {
			p.setto("ble")
		} else if p.ends("iz") {
			p.setto("ize")
		} else if p.doublec(p.k) {
			p.k--
			switch p.b[p.k] {
			case 'l', 's', 'z':
				p.k++
			}
		} else if p.m() == 1 && p.cvc(p.k) {
			p.setto("e")
		}
	}
}

func (p *porterStemmer) step1c() {
	if p.ends("y") && p.vowelinstem() {
		p.b[p.k] = 'i'
	}
}

func (p *porterStemmer) step2() {
	if p.k == 0 {
		return
	}
	switch p.b[p.k-1] {
	case 'a':
		if p.ends("ational") {
			p.r("ate")
		} else if p.ends("tional") {
			p.r("tion")
		}
	case 'c':
		if p.ends("enci") {
			p.r("ence")
		} else if p.ends("anci") {
			p.r("ance")
		}
	case 'e':
		if p.ends("izer") {
			p.r("ize")
		}
	case 'l':
		if p.ends("bli") {
			p.r("ble")
		} else if p.ends("alli") {
			p.r("al")
		} else if p.ends("entli") {
			p.r("ent")
		} else if p.ends("eli") {
			p.r("e")
		} else if p.ends("ousli") {
			p.r("ous")
		}
	case 'o':
		if p.ends("ization") {
			p.r("ize")
		} else if p.ends("ation") {
			p.r("ate")
		} else if p.ends("ator") {
			p.r("ate")
		}
	case 's':
		if p.ends("alism") {
			p.r("al")
		} else if p.ends("iveness") {
			p.r("ive")
		} else if p.ends("fulness") {
			p.r("ful")
		} else if p.ends("ousness") {
			p.r("ous")
		}
	case 't':
		if p.ends("aliti") {
			p.r("al")
		} else if p.ends("iviti") {
			p.r("ive")
		} else if p.ends("biliti") {
			p.r("ble")
		}
	case 'g':
		if p.ends("logi") {
			p.r("log")
		}
	}
}

func (p *porterStemmer) step3() {
	switch p.b[p.k] {
	case 'e':
		if p.ends("icate") {
			p.r("ic")
		} else if p.ends("ative") {
			p.r("")
		} else if p.ends("alize") {
			p.r("al")
		}
	case 'i':
		if p.ends("iciti") {
			p.r("ic")
		}
	case 'l':
		if p.ends("ical") {
			p.r("ic")
		} else if p.ends("ful") {
			p.r("")
		}
	case 's':
		if p.ends("ness") {
			p.r("")
		}
	}
}

func (p *porterStemmer) step4() {
	if p.k == 0 {
		return
	}
	switch p.b[p.k-1] {
	case 'a':
		if p.ends("al") {
			break
		}
		return
	case 'c':
		if p.ends("ance") || p.ends("ence") {
			break
		}
		return
	case 'e':
		if p.ends("er") {
			break
		}
		return
	case 'i':
		if p.ends("ic") {
			break
		}
		return
	case 'l':
		if p.ends("able") || p.ends("ible") {
			break
		}
		return
	case 'n':
		if p.ends("ant") || p.ends("ement") || p.ends("ment") || p.ends("ent") {
			break
		}
		return
	case 'o':
		if p.ends("ion") && p.j >= 0 && (p.b[p.j] == 's' || p.b[p.j] == 't') {
			break
		}
		if p.ends("ou") {
			break
		}
		return
	case 's':
		if p.ends("ism") {
			break
		}
		return
	case 't':
		if p.ends("ate") || p.ends("iti") {
			break
		}
		return
	case 'u':
		if p.ends("ous") {
			break
		}
		return
	case 'v':
		if p.ends("ive") {
			break
		}
		return
	case 'z':
		if p.ends("ize") {
			break
		}
		return
	default:
		return
	}
	if p.m() > 1 {
		p.k = p.j
	}
}

func (p *porterStemmer) step5() {
	p.j = p.k
	if p.b[p.k] == 'e' {
		a := p.m()
		if a > 1 || a == 1 && !p.cvc(p.k-1) {
			p.k--
		}
	}
	if p.b[p.k] == 'l' && p.doublec(p.k) && p.m() > 1 {
		p.k--
	}
}
