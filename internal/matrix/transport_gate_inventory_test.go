package matrix

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The transport gate (scripts/transport_gate.sh) declares the adaptermux-v2
// inventory it checks a report against. This test renders that declaration
// from the generator, so adding, removing or recategorising a cell without
// updating the gate, or the other way round, fails here.
func TestTransportGateDeclaresTheAdapterMuxV2Inventory(t *testing.T) {
	t.Parallel()

	script, err := os.ReadFile(filepath.Join("..", "..", "scripts", "transport_gate.sh"))
	if err != nil {
		t.Fatalf("read transport gate: %v", err)
	}
	text := string(script)
	block := renderGateInventoryDeclaration(GenerateAdapterMuxV2Cases(""))
	if count := strings.Count(text, block); count != 1 {
		t.Fatalf("transport gate declaration differs from the generated inventory (found %d copies); want exactly:\n%s", count, block)
	}
}

func TestTransportGateDeclarationRenderingCoversEveryCellField(t *testing.T) {
	t.Parallel()

	base := GenerateAdapterMuxV2Cases("")
	want := renderGateInventoryDeclaration(base)
	mutations := map[string]func(cases []TopologyCase){
		"case id":    func(cases []TopologyCase) { cases[0].ID = "ENS-AD13" },
		"row":        func(cases []TopologyCase) { cases[len(cases)-1].AdapterMux.Row = "ENS" },
		"southbound": func(cases []TopologyCase) { cases[0].AdapterMux.Southbound = TransportENH },
		"invariant":  func(cases []TopologyCase) { cases[0].AdapterMux.Invariant = "AD02" },
		"category":   func(cases []TopologyCase) { category := CategoryRespec; cases[0].AdapterMux.Reserved = &category },
		"executable": func(cases []TopologyCase) {
			for _, testCase := range cases {
				if testCase.ID == "ENS-PX05" {
					testCase.AdapterMux.Reserved = nil
					return
				}
			}
		},
		"cell count":  func(cases []TopologyCase) {},
		"xf reason":   func(cases []TopologyCase) {},
		"xf case":     func(cases []TopologyCase) {},
		"bi02 reason": func(cases []TopologyCase) {},
	}
	for name, mutate := range mutations {
		name, mutate := name, mutate
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cases := GenerateAdapterMuxV2Cases("")
			for index := range cases {
				cell := *cases[index].AdapterMux
				cases[index].AdapterMux = &cell
			}
			mutate(cases)
			var got string
			switch name {
			case "cell count":
				got = renderGateInventoryDeclaration(cases[:len(cases)-1])
			case "xf reason":
				got = renderGateDeclaration(cases, CategoryBI02.Reason, []ExpectedFailure{{ID: "XF-01", CaseID: "TCP-CX01", Reason: "other"}})
			case "xf case":
				got = renderGateDeclaration(cases, CategoryBI02.Reason, []ExpectedFailure{{ID: "XF-01", CaseID: "UDP-CX01", Reason: AdapterMuxV2ExpectedFailures[0].Reason}})
			case "bi02 reason":
				got = renderGateDeclaration(cases, "other", AdapterMuxV2ExpectedFailures)
			default:
				got = renderGateInventoryDeclaration(cases)
			}
			if got == want {
				t.Fatalf("mutating the %s does not change the rendered declaration", name)
			}
		})
	}
}

// The smoke command names the inventory version whose cells it judges.
func TestSmokeCommandDeclaresTheAdapterMuxV2InventoryVersion(t *testing.T) {
	t.Parallel()

	script, err := os.ReadFile(filepath.Join("..", "..", "scripts", "adaptermux_v2_smoke.py"))
	if err != nil {
		t.Fatalf("read smoke command: %v", err)
	}
	want := fmt.Sprintf("\nINVENTORY_VERSION = %q\n", AdapterMuxV2InventoryVersion)
	if count := strings.Count(string(script), want); count != 1 {
		t.Fatalf("smoke command declares %q %d times; want once", strings.TrimSpace(want), count)
	}
}

// The runner README states the number of cells of each category and of the
// executable cells.
func TestRunnerReadmeCountsTheAdapterMuxV2Categories(t *testing.T) {
	t.Parallel()

	readme, err := os.ReadFile(filepath.Join("..", "..", "cmd", "matrix-runner", "README.md"))
	if err != nil {
		t.Fatalf("read runner README: %v", err)
	}
	counts := map[string]int{}
	executable := 0
	for _, testCase := range GenerateAdapterMuxV2Cases("") {
		if reserved := testCase.AdapterMux.Reserved; reserved != nil {
			counts[reserved.ID]++
			continue
		}
		executable++
	}
	rows := 0
	for _, line := range strings.Split(string(readme), "\n") {
		if !strings.HasPrefix(line, "| BI-") && !strings.HasPrefix(line, "| PL-") {
			continue
		}
		rows++
		fields := strings.Split(strings.Trim(line, "|"), "|")
		id := strings.TrimSpace(fields[0])
		if got, want := strings.TrimSpace(fields[len(fields)-1]), fmt.Sprint(counts[id]); got != want {
			t.Errorf("README counts %s cells of %s; the inventory has %s", got, id, want)
		}
	}
	if rows != len(counts) {
		t.Errorf("README lists %d categories; the inventory has %v", rows, counts)
	}
	if want := fmt.Sprintf("The %d executable cells", executable); !strings.Contains(string(readme), want) {
		t.Errorf("README lacks %q", want)
	}
}

// The gate reads the report the runner writes. A dry run of every cell, with
// each executable cell then marked as passed, is a complete report; the check
// embedded in the gate must accept it.
func TestTransportGateAcceptsTheRunnersReport(t *testing.T) {
	t.Parallel()

	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	script, err := os.ReadFile(filepath.Join("..", "..", "scripts", "transport_gate.sh"))
	if err != nil {
		t.Fatalf("read transport gate: %v", err)
	}
	const marker = "ADAPTERMUX_V2_REPORT_CHECK"
	_, rest, found := strings.Cut(string(script), "<<'"+marker+"'")
	if found {
		_, rest, found = strings.Cut(rest, "\n")
	}
	check, _, closed := strings.Cut(rest, "\n"+marker+"\n")
	if !found || !closed {
		t.Fatalf("the transport gate carries no %s document", marker)
	}

	outputDir := filepath.Join(t.TempDir(), "results")
	if _, err := runV2DryRun(t, outputDir, v2Invocation{
		session: "session-a", candidate: "candidate-a", target: "local", setup: "setup-a",
	}); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	indexPath := filepath.Join(outputDir, "index.json")
	data, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	var report map[string]any
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatalf("decode index: %v", err)
	}
	for _, value := range report["cases"].([]any) {
		verdict := value.(map[string]any)
		if verdict["status"] == actualStatusPlanned {
			verdict["outcome"] = caseOutcomePass
		}
	}
	if err := writeJSON(indexPath, report); err != nil {
		t.Fatalf("write index: %v", err)
	}

	command := exec.Command(python, "-I", "-", indexPath)
	command.Stdin = strings.NewReader(check)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("gate check: %v: %s", err, output)
	}
	if !strings.Contains(string(output), fmt.Sprintf("transport gate: PASS (suite=adaptermux-v2, matrix_inventory_version=%s, total=173;", AdapterMuxV2InventoryVersion)) {
		t.Fatalf("gate check did not accept the runner's report:\n%s", output)
	}
}

func renderGateInventoryDeclaration(cases []TopologyCase) string {
	return renderGateDeclaration(cases, CategoryBI02.Reason, AdapterMuxV2ExpectedFailures)
}

func renderGateDeclaration(cases []TopologyCase, bi02Reason string, expectedFailures []ExpectedFailure) string {
	var builder strings.Builder
	builder.WriteString("# BEGIN adaptermux-v2 inventory declaration\n")
	fmt.Fprintf(&builder, "INVENTORY_VERSION = %q\n", AdapterMuxV2InventoryVersion)
	fmt.Fprintf(&builder, "SUITE = %q\n", SuiteAdapterMuxV2)
	builder.WriteString("# Accepted categories: the outcome a cell of the category carries and the\n")
	builder.WriteString("# reason string it must name. BI-01 applies to executable cells only.\n")
	builder.WriteString("CATEGORIES = {\n")
	fmt.Fprintf(&builder, "    %q: (%q, %q),\n", "BI-01", caseOutcomeBlocked, infraReasonAdapterNoSignal)
	bi02 := CategoryBI02
	bi02.Reason = bi02Reason
	for _, category := range []ReservedCategory{bi02, CategoryPL01, CategoryPL04} {
		if !category.GateAccepts {
			continue
		}
		fmt.Fprintf(&builder, "    %q: (%q, %q),\n", category.ID, category.Outcome, category.Reason)
	}
	builder.WriteString("}\n")
	builder.WriteString("EXPECTED_FAILURES = {\n")
	for _, entry := range expectedFailures {
		fmt.Fprintf(&builder, "    %q: (%q, %q),\n", entry.CaseID, entry.ID, entry.Reason)
	}
	builder.WriteString("}\n")
	builder.WriteString("# case_id, row whose hardware setup runs it, southbound transport, invariant,\n")
	builder.WriteString("# reserved category (\"-\" for an executable cell).\n")
	builder.WriteString("CELLS = \"\"\"\n")
	for _, testCase := range cases {
		cell := testCase.AdapterMux
		category := "-"
		if cell.Reserved != nil {
			category = cell.Reserved.ID
		}
		fmt.Fprintf(&builder, "%s %s %s %s %s\n", testCase.ID, cell.Row, cell.Southbound, cell.Invariant, category)
	}
	builder.WriteString("\"\"\"\n")
	builder.WriteString("# END adaptermux-v2 inventory declaration\n")
	return builder.String()
}
