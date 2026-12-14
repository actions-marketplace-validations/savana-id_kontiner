#!/usr/bin/env python3
"""Run a composite GitHub Action locally the way the runner does, for tests.

  run-composite.py ACTION_DIR WORKDIR input=value ... [input=@file ...]

Supports what kontiner-deploy uses: inputs (required, default), steps with
`shell: bash`, `id`, `env`, `run`, and `if: always()`; ${{ inputs.X }} and
${{ steps.ID.outputs.Y }} expressions; GITHUB_OUTPUT (name=value and
heredoc form), GITHUB_STEP_SUMMARY, GITHUB_ACTION_PATH, RUNNER_TEMP; action
outputs. Like the runner, after a failing step it runs only `if: always()`
steps, and the action fails with the first failure. Prints a JSON
object {"exit": N, "outputs": {...}, "failedStep": ID} on the last line.
"""
import json, os, re, subprocess, sys, tempfile

import yaml

EXPR = re.compile(r"\$\{\{\s*(inputs|steps)\.([A-Za-z0-9_-]+)(?:\.outputs\.([A-Za-z0-9_-]+))?\s*\}\}")


def parse_outputs(path):
    out, lines = {}, open(path).read().split("\n")
    i = 0
    while i < len(lines):
        line = lines[i]
        if "<<" in line and ("=" not in line or line.index("<<") < line.index("=")):
            name, delim = line.split("<<", 1)
            val = []
            i += 1
            while i < len(lines) and lines[i] != delim:
                val.append(lines[i])
                i += 1
            out[name] = "\n".join(val)
        elif "=" in line:
            name, val = line.split("=", 1)
            out[name] = val
        i += 1
    return out


def main():
    action_dir, workdir = os.path.abspath(sys.argv[1]), os.path.abspath(sys.argv[2])
    spec = yaml.safe_load(open(os.path.join(action_dir, "action.yml")))
    given = {}
    for arg in sys.argv[3:]:
        k, v = arg.split("=", 1)
        given[k] = open(v[1:]).read() if v.startswith("@") else v
    inputs = {}
    for name, meta in spec.get("inputs", {}).items():
        val = given.pop(name, meta.get("default", ""))
        if meta.get("required") and not val:
            # The runner only warns; the action must validate itself.
            print(f"warning: input {name} is required", file=sys.stderr)
        inputs[name] = "" if val is None else str(val)
    if given:
        print(f"warning: unexpected inputs {sorted(given)}", file=sys.stderr)

    temp = os.path.join(workdir, "runner-temp")
    os.makedirs(temp, exist_ok=True)
    summary = os.path.join(workdir, "summary.md")
    open(summary, "a").close()
    steps = {}

    def ev(s):
        def sub(m):
            if m.group(1) == "inputs":
                return inputs.get(m.group(2), "")
            return steps.get(m.group(2), {}).get(m.group(3), "")
        return EXPR.sub(sub, str(s))

    assert spec["runs"]["using"] == "composite"
    failed, code = None, 0
    for n, step in enumerate(spec["runs"]["steps"]):
        assert step["shell"] == "bash", "only bash steps are supported"
        cond = str(step.get("if", "success()")).strip()
        assert cond in ("success()", "always()"), f"unsupported if: {cond}"
        if failed and cond != "always()":
            continue
        sid = step.get("id", f"__{n}")
        outfile = tempfile.mktemp(dir=temp, prefix="output-")
        open(outfile, "w").close()
        env = {k: v for k, v in os.environ.items() if not k.startswith(("INPUT_", "GITHUB_", "RUNNER_"))}
        env.update(GITHUB_ACTION_PATH=action_dir, GITHUB_OUTPUT=outfile, GITHUB_STEP_SUMMARY=summary,
                   GITHUB_WORKSPACE=workdir, RUNNER_TEMP=temp, RUNNER_OS="Linux",
                   RUNNER_ARCH={"x86_64": "X64", "aarch64": "ARM64"}.get(os.uname().machine, os.uname().machine))
        for k, v in (step.get("env") or {}).items():
            env[k] = ev(v)
        script = tempfile.mktemp(dir=temp, prefix="step-", suffix=".sh")
        with open(script, "w") as f:
            f.write(ev(step["run"]))
        code = subprocess.run(["bash", "--noprofile", "--norc", "-eo", "pipefail", script],
                              cwd=workdir, env=env).returncode
        steps[sid] = parse_outputs(outfile)
        if code != 0 and not failed:
            failed, final = sid, code
    code = final if failed else 0
    outputs = {k: ev(v["value"]) for k, v in spec.get("outputs", {}).items()}
    print(json.dumps({"exit": code, "outputs": outputs, "failedStep": failed}))
    sys.exit(code)


if __name__ == "__main__":
    main()
