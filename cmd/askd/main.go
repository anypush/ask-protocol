// Command askd is the reference server of Ask 1.0: one binary, one SQLite file, no other services.
//
//	askd serve                     run the server (first start: makes a person and a channel, prints both once)
//	askd channel add NAME          make a channel and print its address
//	askd channel list              list the channels and their addresses
//	askd channel new-token NAME    replace a channel's token (its old address stops working)
//	askd channel delete NAME       delete a channel and its messages
//	askd person add NAME           add a person who reads and answers, and print their key
//	askd person new-key NAME       replace a person's key
//	askd person list               list the people
//
// Every command takes -db (default askd.db, or $ASKD_DB) and -base-url (or $ASKD_BASE_URL).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/anypush/ask-protocol/internal/server"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "askd:", err)
		os.Exit(1)
	}
}

const usage = `askd is the reference server of Ask 1.0.

  askd serve                     run the server
  askd channel add NAME          make a channel and print its address
  askd channel list              list the channels and their addresses
  askd channel new-token NAME    replace a channel's token
  askd channel delete NAME       delete a channel and its messages
  askd person add NAME           add a person and print their key
  askd person new-key NAME       replace a person's key
  askd person list               list the people
  askd version                   print the version

Run "askd serve -h" for the server's options.`

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func run(args []string) error {
	if len(args) == 0 {
		fmt.Println(usage)
		return nil
	}
	switch args[0] {
	case "serve":
		return serve(args[1:])
	case "channel":
		return channel(args[1:])
	case "person":
		return person(args[1:])
	case "version":
		fmt.Println("askd", server.Version)
		return nil
	case "-h", "--help", "help":
		fmt.Println(usage)
		return nil
	}
	return fmt.Errorf("unknown command %q\n\n%s", args[0], usage)
}

type common struct {
	db, base string
}

func (c *common) flags(fs *flag.FlagSet) {
	fs.StringVar(&c.db, "db", env("ASKD_DB", "askd.db"), "the SQLite database file ($ASKD_DB)")
	fs.StringVar(&c.base, "base-url", env("ASKD_BASE_URL", ""), "the server's public address, such as https://ask.example.com ($ASKD_BASE_URL)")
}

func (c *common) baseOr(addr string) string {
	if c.base != "" {
		return strings.TrimRight(c.base, "/")
	}
	host := addr
	if strings.HasPrefix(host, ":") {
		host = "localhost" + host
	}
	return "http://" + host
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	var c common
	c.flags(fs)
	addr := fs.String("addr", env("ASKD_ADDR", ":8080"), "the address to listen on ($ASKD_ADDR)")
	local := fs.Bool("allow-local-callbacks", false, "allow http callbacks and callbacks to private addresses: for testing on one machine only")
	beat := fs.Duration("beat", 10*time.Second, "how often a held call writes a space")
	rate := fs.Int("rate", 60, "messages a channel may send a minute (-1: no limit)")
	fs.Parse(args)

	store, err := server.Open(c.db)
	if err != nil {
		return err
	}
	defer store.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := firstStart(ctx, store, c.baseOr(*addr)); err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	srv, err := server.New(ctx, store, server.Config{BaseURL: c.base, Beat: *beat, RatePerMinute: *rate,
		LocalCallbacks: *local, Log: log})
	if err != nil {
		return err
	}
	if *local {
		log.Warn("callbacks may go to http and private addresses: this server does not conform, use it for testing only")
	}
	hs := &http.Server{Addr: *addr, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: time.Minute, IdleTimeout: 2 * time.Minute}
	runCtx, cancelRun := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { srv.Run(runCtx); close(done) }()
	errc := make(chan error, 1)
	go func() { errc <- hs.ListenAndServe() }()
	log.Info("askd listening", "addr", *addr, "inbox", c.baseOr(*addr)+"/inbox", "db", c.db)
	select {
	case err := <-errc:
		cancelRun()
		return err
	case <-ctx.Done():
	}
	log.Info("askd stopping")
	srv.Close() // held calls answer pending
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = hs.Shutdown(sctx)
	cancelRun()
	<-done
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

// firstStart makes a person and a channel on an empty database and prints their key and address once.
func firstStart(ctx context.Context, store *server.Store, base string) error {
	people, err := store.People(ctx)
	if err != nil {
		return err
	}
	chans, err := store.Channels(ctx)
	if err != nil || len(people) > 0 || len(chans) > 0 {
		return err
	}
	key, err := store.AddPerson(ctx, "me")
	if err != nil {
		return err
	}
	ch, err := store.AddChannel(ctx, "default")
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, `
First start. Keep these two; they are shown once.

  Your key, to sign in to the inbox at %s/inbox:
    %s

  The channel address, to send and ask:
    %s

  Try:  curl -H "Actions: Yes, No" -H "Wait: 2m" -d "Does it work?" %s

`, base, key, server.ChannelAddress(base, ch.Token), server.ChannelAddress(base, ch.Token))
	return nil
}

func openStore(fs *flag.FlagSet, args []string) (*server.Store, common, []string, error) {
	var c common
	c.flags(fs)
	fs.Parse(args)
	s, err := server.Open(c.db)
	return s, c, fs.Args(), err
}

func channel(args []string) error {
	if len(args) == 0 {
		return errors.New("channel add|list|new-token|delete")
	}
	fs := flag.NewFlagSet("channel "+args[0], flag.ExitOnError)
	store, c, rest, err := openStore(fs, args[1:])
	if err != nil {
		return err
	}
	defer store.Close()
	ctx := context.Background()
	base := c.baseOr(env("ASKD_ADDR", ":8080"))
	name := strings.Join(rest, " ")
	find := func() (server.Channel, error) {
		chans, err := store.Channels(ctx)
		if err != nil {
			return server.Channel{}, err
		}
		for _, ch := range chans {
			if ch.Name == name || strconv.FormatInt(ch.ID, 10) == name {
				return ch, nil
			}
		}
		return server.Channel{}, fmt.Errorf("there is no channel %q", name)
	}
	switch args[0] {
	case "add":
		ch, err := store.AddChannel(ctx, name)
		if err != nil {
			return err
		}
		fmt.Println(server.ChannelAddress(base, ch.Token))
	case "list":
		chans, err := store.Channels(ctx)
		if err != nil {
			return err
		}
		for _, ch := range chans {
			fmt.Printf("%d\t%s\t%s\n", ch.ID, ch.Name, server.ChannelAddress(base, ch.Token))
		}
	case "new-token":
		ch, err := find()
		if err != nil {
			return err
		}
		if ch, err = store.NewChannelToken(ctx, ch.ID); err != nil {
			return err
		}
		fmt.Println(server.ChannelAddress(base, ch.Token))
	case "delete":
		ch, err := find()
		if err != nil {
			return err
		}
		return store.DeleteChannel(ctx, ch.ID)
	default:
		return fmt.Errorf("unknown channel command %q", args[0])
	}
	return nil
}

func person(args []string) error {
	if len(args) == 0 {
		return errors.New("person add|new-key|list")
	}
	fs := flag.NewFlagSet("person "+args[0], flag.ExitOnError)
	store, _, rest, err := openStore(fs, args[1:])
	if err != nil {
		return err
	}
	defer store.Close()
	ctx := context.Background()
	name := strings.Join(rest, " ")
	switch args[0] {
	case "add":
		key, err := store.AddPerson(ctx, name)
		if err != nil {
			return err
		}
		fmt.Println(key)
	case "new-key":
		key, err := store.ResetPersonKey(ctx, name)
		if err != nil {
			return err
		}
		fmt.Println(key)
	case "list":
		people, err := store.People(ctx)
		if err != nil {
			return err
		}
		for _, p := range people {
			fmt.Printf("%d\t%s\n", p.ID, p.Name)
		}
	default:
		return fmt.Errorf("unknown person command %q", args[0])
	}
	return nil
}
