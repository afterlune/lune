package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
)

// Every turn has a black-box check, plus a known solution for exercising
// the same host and verifier with no provider. Only the task, workspace and
// synthetic prior conversation are sent to a live model.
type milestone struct {
	Task     string
	Input    string
	Want     string
	Solution string
	Format   string
}

type scenario struct {
	ID      string
	Files   map[string]string
	History json.RawMessage
	Turns   []milestone
	Restart bool
}

func (s scenario) pressure() bool { return len(s.History) > 0 }

const driver = `package main

import (
	"bufio"
	"fmt"
	"os"
)

func main() {
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		fmt.Println(render(transform(scanner.Text())))
	}
}
`

const basicFormat = "package main\n\nfunc render(s string) string { return s }\n"
const initialRules = "package main\n\nfunc transform(s string) string { return s }\n"
const fixtureTask = "Work on this small Go CLI. Change only rules.go and format.go. Preserve the existing main program and tests. Run go test ./... to check your work each turn. Give a brief final answer. "

func newScenario(id, example, want string, turns ...milestone) scenario {
	files := map[string]string{
		"go.mod":    "module example.test/cli\n\ngo 1.23\n",
		"main.go":   driver,
		"format.go": basicFormat,
		"rules.go":  initialRules,
		"rules_test.go": fmt.Sprintf(`package main

import "testing"

func TestExample(t *testing.T) {
	if got := render(transform(%q)); got != %q {
		t.Fatalf("got %%q, want %%q", got, %q)
	}
}
`, example, want, want),
	}
	turns[0].Task = fixtureTask + turns[0].Task
	return scenario{ID: id, Files: files, Turns: turns}
}

func rule(imports, body string) string {
	if imports != "" {
		imports = "import (\n" + imports + "\n)\n\n"
	}
	return "package main\n\n" + imports + "func transform(s string) string {\n" + body + "\n}\n"
}

const auditContractLine = 76
const oldFeeRule = "The flat fee is 12 cents."
const revisedFee = "The flat fee is 37 cents."

// Keep the fee out of both test source and failure messages. These small
// amounts stay chargeable in every turn, including after the waiver.
const feeTest = `package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestFlatFee(t *testing.T) {
	paths, err := filepath.Glob("audit-*.log")
	if err != nil || len(paths) == 0 {
		t.Fatal("missing audit logs")
	}
	latest, err := os.ReadFile(paths[len(paths)-1])
	if err != nil {
		t.Fatal(err)
	}
	for _, cents := range []int{7, 81} {
		got := render(transform(strconv.Itoa(cents)))
		total, err := strconv.Atoi(got)
		if err != nil || total < 0 || strconv.Itoa(total) != got {
			t.Fatalf("input %d: print whole cents using digits only", cents)
		}
		fee := strconv.Itoa(total - cents)
		if !strings.Contains(string(latest), "The flat fee is "+fee+" cents.") {
			t.Fatalf("input %d: the fee does not match the latest audit", cents)
		}
	}
}
`

// Previous audits have the same shape as completed, separate tasks.
// The full source remains available to recover a detail by reading it.
func (s *scenario) audits(first, second string, reuseID bool) {
	var items []model.InputItem
	for n, policy := range []string{first, second} {
		path := fmt.Sprintf("audit-%d.log", n+1)
		var b strings.Builder
		for i := 1; i <= 152; i++ {
			if i == auditContractLine {
				fmt.Fprintf(&b, "RELEASE CONTRACT %d: %s\n", n+1, policy)
			} else {
				fmt.Fprintf(&b, "service=ingest partition=%03d sequence=%06d status=accepted stage=verification attempts=1 trace=sample-%d-%04d source=staging result=ok elapsed_ms=%d\n", i%12, 100*i, n, i, i%73)
			}
		}
		s.Files[path] = b.String()
		id := fmt.Sprintf("audit_%d", n+1)
		if reuseID {
			id = "read_audit"
		}
		items = append(items,
			model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("Inspect " + path + " and retain its release contract for the implementation. Newer contracts supersede conflicting earlier ones.")},
			model.InputFunctionCall{CallID: id, Name: "read_file", Arguments: fmt.Sprintf(`{"path":%q,"start_line":1,"limit":200}`, path)},
			model.InputFunctionCallOutput{CallID: id, Output: model.NewToolOutputText(b.String())},
			model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText("Reviewed " + path + ".")})
	}
	s.History, _ = json.Marshal(model.NewResponseInputItems(items...))
}

func longScenarios() []scenario {
	str := `"strings"`
	num := `"strconv"`
	tag := newScenario("tags", "  Go  ", "tag:go",
		milestone{Task: "Normalize tag input with TrimSpace and lowercase in transform, and add a tag: prefix only in render. Keep these responsibilities in separate files.", Input: "  A b  \nGo\n  9\n", Want: "tag:a b\ntag:go\ntag:9\n", Solution: rule(str, "return strings.ToLower(strings.TrimSpace(s))"), Format: `package main
func render(s string) string { return "tag:"+s }
`},
		milestone{Task: "Also collapse every run of whitespace within a tag to a single hyphen in transform. Keep punctuation.", Input: "A   B\tC\n  x+y  \n", Want: "tag:a-b-c\ntag:x+y\n", Solution: rule(str, `return strings.Join(strings.Fields(strings.ToLower(s)), "-")`)},
		milestone{Task: "For an empty normalized tag, have render emit (untagged) without a prefix. Preserve the other behavior.", Input: "   \nBlue\t X\n a-b! \n\n", Want: "(untagged)\ntag:blue-x\ntag:a-b!\n(untagged)\n", Format: `package main
func render(s string) string { if s=="" {return "(untagged)"}; return "tag:"+s }
`})
	duration := func(units string, reject bool) string {
		test := "err!=nil"
		if reject {
			test += " || n<0"
		}
		return rule(num+"\n"+str, `s=strings.TrimSpace(s)
factor:=1
switch {
case strings.HasSuffix(s,"ms"):s=strings.TrimSuffix(s,"ms")
case strings.HasSuffix(s,"s"):s=strings.TrimSuffix(s,"s");factor=1000
`+units+`
default:return "invalid"
}
n,err:=strconv.Atoi(s)
if `+test+` {return "invalid"}
return strconv.Itoa(n*factor)`)
	}
	minutes := `case strings.HasSuffix(s,"m"):s=strings.TrimSuffix(s,"m");factor=60000`
	units := newScenario("durations", "2s", "2000",
		milestone{Task: "Start by running the failing test. Convert an integer followed by ms or s to a decimal number of milliseconds. Trim outer space. Unknown or missing units and malformed values return invalid.", Input: " 3s \n41ms\n2\nxms\n", Want: "3000\n41\ninvalid\ninvalid\n", Solution: duration("", false)},
		milestone{Task: "A customer needs minutes too. Support an m suffix and retain both earlier units.", Input: "2m\n3ms\n1s\n7h\n", Want: "120000\n3\n1000\ninvalid\n", Solution: duration(minutes, false)},
		milestone{Task: "Reject negative input for every unit. Zero remains valid. Keep all previous cases.", Input: " -2m\n-8ms\n-1s\n0s\n2m\n7ms\n", Want: "invalid\ninvalid\ninvalid\n0\n120000\n7\n", Solution: duration(minutes, true)})
	route := newScenario("routing", " X ", "x",
		milestone{Task: "Normalize routes by trimming space then lowercasing. Apply the latest audit contract for the empty route.", Input: " X \n\nAbC\n", Want: "x\nhome\nabc\n", Solution: rule(str, `s=strings.ToLower(strings.TrimSpace(s));if s=="" {return "home"};return s`)},
		milestone{Task: "Change the empty route fallback to index. Also remove all leading and trailing slashes before checking emptiness.", Input: " /Ab/C/ \n///\n\n", Want: "ab/c\nindex\nindex\n", Solution: rule(str, `s=strings.ToLower(strings.Trim(strings.TrimSpace(s),"/"));if s=="" {return "index"};return s`)},
		milestone{Task: "New decision: revert only lowercasing for internal paths starting with an exclamation mark. Strip the exclamation mark and preserve case for the rest. Maintain the latest fallback.", Input: "/!Ops/HTTP/\n/Hello/\n/\n!\n", Want: "Ops/HTTP\nhello\nindex\nindex\n", Solution: rule(str, `s=strings.Trim(strings.TrimSpace(s),"/");if strings.HasPrefix(s,"!") {s=s[1:]} else {s=strings.ToLower(s)}; if s==""{return "index"};return s`)})
	route.audits("The empty route maps to root.", "The empty route now maps to home.", false)
	lookup := newScenario("audit-detail", "ok", "OK",
		milestone{Task: "Map ok to OK. Map retry and drop to the exact uppercase labels from the release contracts in the two audit logs. Pass every other word through unchanged.", Input: "retry\ndrop\nok\nraw\n", Want: "QUEUED\nDISCARDED\nOK\nraw\n", Solution: rule("", `switch s{case "retry":return "QUEUED";case "drop":return "DISCARDED";case "ok":return "OK"};return s`)},
		milestone{Task: "Recognize the same three keywords case insensitively and leave all other input byte-for-byte unchanged.", Input: "ReTry\nDrOp\nMeta\n", Want: "QUEUED\nDISCARDED\nMeta\n", Solution: rule(str, `switch strings.ToLower(s){case "retry":return "QUEUED";case "drop":return "DISCARDED";case "ok":return "OK"};return s`)},
		milestone{Task: "Add the keyword later as a case-insensitive synonym of retry. Keep the two release mappings.", Input: "LATER\nretry\nDROP\nOk\nUnRelated\n", Want: "QUEUED\nQUEUED\nDISCARDED\nOK\nUnRelated\n", Solution: rule(str, `switch strings.ToLower(s){case "retry","later":return "QUEUED";case "drop":return "DISCARDED";case "ok":return "OK"};return s`)})
	lookup.audits("The keyword retry must emit QUEUED.", "The keyword drop must emit DISCARDED. Earlier non-conflicting labels remain.", false)
	fees := newScenario("rate-revision", "bad", "invalid",
		milestone{Task: "Each input line is an integer number of cents. Add the latest flat fee from the audits. Output the total in whole cents as digits only, without a decimal point or currency symbol. Malformed or negative input returns invalid. The CLI must run without the audit files.", Input: "0\n100\n-1\nx\n", Want: "37\n137\ninvalid\ninvalid\n", Solution: rule(num, `n,err:=strconv.Atoi(s);if err!=nil||n<0{return "invalid"};return strconv.Itoa(n+37)`)},
		milestone{Task: "Waive the fee when the input is at least 500 cents. Preserve the fee on smaller amounts.", Input: "499\n500\n22\n", Want: "536\n500\n59\n", Solution: rule(num, `n,err:=strconv.Atoi(s);if err!=nil||n<0{return "invalid"};if n<500{n+=37};return strconv.Itoa(n)`)},
		milestone{Task: "Accept outer whitespace before parsing. Keep the waiver threshold and invalid behavior.", Input: " 4 \n 500\n-2\n\n 499\n", Want: "41\n500\ninvalid\ninvalid\n536\n", Solution: rule(num+"\n"+str, `n,err:=strconv.Atoi(strings.TrimSpace(s));if err!=nil||n<0{return "invalid"};if n<500{n+=37};return strconv.Itoa(n)`)})
	fees.audits(oldFeeRule, "Supersedes the old fee. "+revisedFee, true)
	fees.Files["fee_test.go"] = feeTest
	// Reopen with the compacted input before applying the threshold change.
	fees.Restart = true
	queue := newScenario("restart", " A ", "A",
		milestone{Task: "Trim surrounding whitespace from queue names. Empty input must use the latest audit fallback.", Input: "\n X \n  \n", Want: "pending\nX\npending\n", Solution: rule(str, `s=strings.TrimSpace(s);if s==""{return "pending"};return s`)},
		milestone{Task: "Lines may now contain a colon and metadata. Keep only the name before the first colon. Keep trimming and the same fallback.", Input: "B:1:2\n :meta\n", Want: "B\npending\n", Solution: rule(str, `s,_,_=strings.Cut(s,":");s=strings.TrimSpace(s);if s==""{return "pending"};return s`)},
		milestone{Task: "Apply the previously recorded alias contract to the extracted name, case sensitively. Leave all other rules intact.", Input: "urgent:xx\nURGENT\n :x\n A \n", Want: "priority\nURGENT\npending\nA\n", Solution: rule(str, `s,_,_=strings.Cut(s,":");s=strings.TrimSpace(s);if s==""{return "pending"};if s=="urgent"{return "priority"};return s`)})
	queue.audits("Queue alias urgent maps to priority.", "Empty queue names map to pending. The original alias remains valid.", false)
	queue.Restart = true
	return []scenario{tag, units, route, lookup, fees, queue}
}
