// Command askconform checks a server against Ask 1.0 (spec/ask-1.0.md).
//
//	ASK_CHANNEL=https://ask.example.com/h/<token> askconform
//
// It sends real messages to the channel. With a way to answer, a callback receiver and the MCP binding it runs
// every check; without them it skips the checks that need them and says so.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"github.com/anypush/ask-protocol/internal/conform"
)

func main() {
	var (
		channel     = flag.String("channel", os.Getenv("ASK_CHANNEL"), "the channel address (env ASK_CHANNEL)")
		answerURL   = flag.String("answer-url", os.Getenv("ASK_ANSWER_URL"), "answer by POSTing {\"answer\": ...} here, {id} replaced by the message id, with Authorization: Bearer $ASK_ANSWER_TOKEN (env ASK_ANSWER_URL)")
		answerCmd   = flag.String("answer-cmd", "", "answer by running this shell command with ASK_ID and ASK_ANSWER set; it prints the server's JSON response")
		cbListen    = flag.String("callback-listen", "", "address to take callbacks on, such as 127.0.0.1:8099")
		cbURL       = flag.String("callback-url", "", "the public https address that reaches -callback-listen")
		localCB     = flag.Bool("local-callbacks", false, "the server allows local callbacks: skip the checks that private and http callback addresses are refused")
		mcpURL      = flag.String("mcp-url", os.Getenv("ASK_MCP_URL"), "the MCP endpoint; its bearer token is env ASK_MCP_TOKEN")
		beat        = flag.Duration("beat-wait", 12*time.Second, "how long to hold a call to see its spaces: longer than the server's beat")
		expiry      = flag.Duration("expiry-budget", 150*time.Second, "how long to wait for an ask to expire on its own; negative skips")
		only        = flag.String("only", "", "comma-separated check name prefixes to run, such as ask.,wait.")
		jsonOut     = flag.Bool("json", false, "print the results as JSON")
		mcpToken    = os.Getenv("ASK_MCP_TOKEN")
		answerToken = os.Getenv("ASK_ANSWER_TOKEN")
	)
	flag.Parse()
	if *channel == "" {
		fmt.Fprintln(os.Stderr, "askconform: give the channel address: ASK_CHANNEL or -channel")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	cfg := conform.Config{Channel: strings.TrimRight(*channel, "/"), CallbackListen: *cbListen, CallbackURL: *cbURL,
		SkipCallbackAddressChecks: *localCB, MCPURL: *mcpURL, MCPToken: mcpToken, BeatWait: *beat, ExpiryBudget: *expiry}
	if *only != "" {
		cfg.Only = strings.Split(*only, ",")
	}
	switch {
	case *answerURL != "":
		cfg.Answer = func(ctx context.Context, id int64, answer string) (json.RawMessage, error) {
			body, _ := json.Marshal(map[string]string{"answer": answer})
			u := strings.ReplaceAll(*answerURL, "{id}", strconv.FormatInt(id, 10))
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
			if err != nil {
				return nil, err
			}
			req.Header.Set("Content-Type", "application/json")
			if answerToken != "" {
				req.Header.Set("Authorization", "Bearer "+answerToken)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return nil, err
			}
			defer resp.Body.Close()
			return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		}
	case *answerCmd != "":
		cfg.Answer = func(ctx context.Context, id int64, answer string) (json.RawMessage, error) {
			cmd := exec.CommandContext(ctx, "sh", "-c", *answerCmd)
			cmd.Env = append(os.Environ(), "ASK_ID="+strconv.FormatInt(id, 10), "ASK_ANSWER="+answer)
			cmd.Stderr = os.Stderr
			return cmd.Output()
		}
	}
	if !*jsonOut {
		cfg.Progress = func(r conform.Result) {
			line := fmt.Sprintf("%-4s %-34s %6s", r.Outcome, r.Name, r.Duration)
			if r.Detail != "" {
				line += "  " + r.Detail
			}
			fmt.Println(line)
		}
	}
	results := conform.Run(ctx, cfg)
	counts := map[string]int{}
	for _, r := range results {
		counts[r.Outcome]++
	}
	if *jsonOut {
		_ = json.NewEncoder(os.Stdout).Encode(results)
	} else {
		fmt.Printf("\n%d passed, %d failed, %d skipped\n", counts["pass"], counts["fail"], counts["skip"])
	}
	if counts["fail"] > 0 {
		os.Exit(1)
	}
}
