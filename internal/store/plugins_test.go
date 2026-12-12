package store

import (
	"fmt"
	"testing"
)

func TestPluginLogKeepsTheLastEntries(t *testing.T) {
	s := open(t)
	defer func(k uint64) { pluginLogKeep = k }(pluginLogKeep)
	pluginLogKeep = 20
	for i := range pluginLogKeep + 5 {
		name := "a"
		if i%2 == 1 {
			name = "b"
		}
		if err := s.LogPlugin(PluginEvent{Plugin: name, Action: "install", To: fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	all, _ := s.PluginLog("", 2*int(pluginLogKeep))
	if len(all) != int(pluginLogKeep) || all[0].To != fmt.Sprint(pluginLogKeep+4) || all[len(all)-1].To != "5" {
		t.Fatalf("%d entries, newest %s, oldest %s", len(all), all[0].To, all[len(all)-1].To)
	}
	bs, _ := s.PluginLog("b", 3)
	if len(bs) != 3 || bs[0].Plugin != "b" || bs[0].To != fmt.Sprint(pluginLogKeep+3) {
		t.Fatalf("%+v", bs)
	}
}

func TestPluginEventQueue(t *testing.T) {
	s := open(t)
	s.PutPlugin(Plugin{Name: "ota"})
	for i := range pluginQueueKeep + 3 {
		s.QueuePluginEvent("ota", []byte(fmt.Sprint(i)))
	}
	s.QueuePluginEvent("other", []byte("x"))
	bs, done, _ := s.PluginEventQueue("ota")
	if len(bs) != pluginQueueKeep || string(bs[0]) != "3" {
		t.Fatalf("%d queued, first %s", len(bs), bs[0])
	}
	done(0)
	if bs, _, _ = s.PluginEventQueue("ota"); string(bs[0]) != "4" {
		t.Fatalf("after one delivered: %s", bs[0])
	}
	s.DeletePlugin("ota")
	if bs, _, _ = s.PluginEventQueue("ota"); len(bs) != 0 {
		t.Fatal("the queue of a removed plugin stays")
	}
	if bs, _, _ = s.PluginEventQueue("other"); len(bs) != 1 {
		t.Fatal("another plugin's queue went too")
	}
}
