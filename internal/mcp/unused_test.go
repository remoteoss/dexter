package mcp

import (
	"strings"
	"testing"
)

func TestUnused(t *testing.T) {
	e := setupTestEnv(t)
	e.indexFile("lib/accounts.ex", `defmodule MyApp.Accounts do
  def used(x), do: x
  def only_tested(x), do: x
  def never_called, do: :ok
end
`)
	e.indexFile("lib/web.ex", `defmodule MyApp.Web.Page do
  def show(x), do: MyApp.Accounts.used(x)
end
`)
	e.indexFile("test/accounts_test.exs", `defmodule MyApp.AccountsTest do
  use ExUnit.Case
  test "it", do: MyApp.Accounts.only_tested(1)
end
`)

	out := mustTool(t, e.session, "dexter_unused", map[string]any{})
	wantContains(t, out, "Only tests call 1 function:")
	wantContains(t, out, "lib/accounts.ex\n  3: MyApp.Accounts.only_tested/1  [tests: test/accounts_test.exs]")
	wantContains(t, out, "Nothing calls 2 functions:")
	wantContains(t, out, "4: MyApp.Accounts.never_called/0")
	wantContains(t, out, "lib/web.ex\n  2: MyApp.Web.Page.show/1")
	if strings.Contains(out, "MyApp.Accounts.used") {
		t.Errorf("used/1 is called from lib, but the report lists it:\n%s", out)
	}

	out = mustTool(t, e.session, "dexter_unused", map[string]any{"only": "tests"})
	if strings.Contains(out, "Nothing calls") {
		t.Errorf("only: tests listed the other group:\n%s", out)
	}

	out = mustTool(t, e.session, "dexter_unused", map[string]any{"path": "lib/web.ex", "ignore": []string{"*.show"}})
	wantContains(t, out, "Nothing calls: no functions.")
	wantContains(t, out, "1 more function matched ignore.")
}
