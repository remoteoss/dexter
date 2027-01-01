ExUnit.start()

defmodule MyApp.Navigation.Single do
  defguard matches(value) when is_integer(value)
end

defmodule MyApp.Navigation.Pair do
  defguard matches(value, expected) when value == expected
end

defmodule MyApp.Navigation.Guards do
  import MyApp.Navigation.Single, only: [matches: 1]
  import MyApp.Navigation.Pair, only: [matches: 2]

  defguardp ready(value) when matches(value) and value > 0

  def dispatch(value)
      when ready(value)
      when matches(value, :retry),
      do: encode(value)

  def dispatch(_), do: :skip

  def describe(value), do: "#{matches(value)}"
  def retry(value), do: "#{matches(value, :retry)}"
  def fallback(value \\ encode(-1)), do: value
  def pipeline(value), do: value |> encode(:event)

  # Keep the line breaks and the two declarations on one line.
  def callback(), do: &(
    encode/1
  )
  def left(value), do: encode(value); def right(value), do: encode(value, :right)

  defp encode(value), do: {:message, value}
  defp encode(value, tag), do: {tag, value}
end

defmodule MyApp.Navigation.GuardCallsTest do
  use ExUnit.Case, async: true
  alias MyApp.Navigation.Guards

  test "stacked guards accept either branch" do
    assert Guards.dispatch(1) == {:message, 1}
    assert Guards.dispatch(:retry) == {:message, :retry}
    assert Guards.dispatch(0) == :skip
    assert Guards.dispatch(:other) == :skip
  end

  test "each interpolation uses its own imported guard" do
    assert Guards.describe(1) == "true"
    assert Guards.describe(:retry) == "false"
    assert Guards.retry(:retry) == "true"
    assert Guards.retry(1) == "false"
  end

  test "defaults, captures, pipes and adjacent declarations keep their arities" do
    assert Guards.fallback() == {:message, -1}
    assert Guards.callback().(1) == Guards.left(1)
    assert Guards.left(1) == {:message, 1}
    assert Guards.right(1) == {:right, 1}
    assert Guards.pipeline(1) == {:event, 1}
  end
end
