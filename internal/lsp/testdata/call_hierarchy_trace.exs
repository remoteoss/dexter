# Run only on this test's self-contained source. Compiler events identify
# the caller and resolved module even for local macros and captures.
defmodule HierarchyTrace do
  def trace({kind, meta, name, arity}, env) when kind in [:local_function, :local_macro],
    do: record(env, meta, env.module, name, arity)

  def trace({kind, meta, mod, name, arity}, env)
      when kind in [:remote_function, :remote_macro, :imported_function, :imported_macro],
      do: record(env, meta, mod, name, arity)

  def trace(_, _), do: :ok

  defp record(%{function: {caller, count}, module: from}, meta, mod, name, arity)
       when mod in [MyApp.Worker, MyApp.Worker.Tools, SharedLib.Tools, SharedLib.One, SharedLib.Two] do
    IO.puts("#{inspect(from)}.#{caller}/#{count} #{inspect(mod)}.#{name}/#{arity} #{meta[:line]}")
    :ok
  end

  defp record(_, _, _, _, _), do: :ok
end

Code.put_compiler_option(:tracers, [HierarchyTrace])
Code.compile_string(IO.read(:stdio, :eof))
