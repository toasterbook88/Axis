#!/usr/bin/env python3
"""Fail unless ci.yml's explain job matches the CI log explainer spec.

The scan is textual, like hack/workflow-action-pins.py. It does not import YAML.
"""

from pathlib import Path
import re
import sys


ROOT = Path(__file__).resolve().parents[1]
WORKFLOW = ROOT / ".github" / "workflows" / "ci.yml"
PIN = "appleboy/LLM-action@775201178d54d7e5c627860a5b61f347da9c65cf"
LEG_ORDER = ("log_test", "model_test", "log_gates", "model_gates", "summary")
PROMPT = re.compile(r"\$\{\{ runner\.temp \}\}/[A-Za-z0-9._-]+")


def explain_jobs(text: str) -> list[str]:
    lines = text.splitlines()
    starts = [i for i, line in enumerate(lines) if re.match(r"^  explain:\s*$", line)]
    bodies: list[str] = []
    for start in starts:
        end = len(lines)
        for index in range(start + 1, len(lines)):
            if re.match(r"^  [A-Za-z0-9_-]+:\s*$", lines[index]):
                end = index
                break
        bodies.append("\n".join(lines[start:end]))
    return bodies


def steps_of(job: str) -> list[str]:
    blocks: list[list[str]] = []
    for line in job.splitlines():
        if line.startswith("      - "):
            blocks.append([line])
        elif blocks:
            blocks[-1].append(line)
    return ["\n".join(block) for block in blocks]


def step_id(block: str) -> str:
    match = re.search(r"^        id:\s*([A-Za-z0-9_-]+)\s*$", block, re.M)
    return match.group(1) if match else ""


def step_if(block: str) -> str:
    match = re.search(r"^        if:\s*(.*)$", block, re.M)
    return match.group(1) if match else ""


def has_continue(block: str) -> bool:
    return re.search(r"^        continue-on-error:\s*true\s*$", block, re.M) is not None


def problems(text: str) -> list[str]:
    found: list[str] = []
    jobs = explain_jobs(text)
    if len(jobs) != 1:
        found.append(f"want exactly one explain job, found {len(jobs)}")
        return found
    job = jobs[0]
    name = re.search(r"^    name:\s*(.+?)\s*$", job, re.M)
    if name is None:
        found.append("explain job has no name")
    elif name.group(1) in ("Test & Build", "govulncheck"):
        found.append(f"explain job name is reserved: {name.group(1)}")
    needs = re.search(r"^    needs:\s*(.+)$", job, re.M)
    if needs is None or re.search(r"\btest\b", needs.group(1)) is None or re.search(r"\bgates\b", needs.group(1)) is None:
        found.append("explain needs must list test and gates")
    job_if = re.search(r"^    if:\s*(.+)$", job, re.M)
    if job_if is None:
        found.append("explain job has no if")
    else:
        expr = job_if.group(1)
        for bit in (
            "!cancelled()",
            "needs.test.result == 'failure'",
            "needs.gates.result == 'failure'",
        ):
            if bit not in expr:
                found.append(f"job if missing {bit}")
        if "success()" in expr or "always()" in expr:
            found.append("job if contains success() or always()")
        wanted = "${{ !cancelled() && (needs.test.result == 'failure' || needs.gates.result == 'failure') }}"
        if expr.strip() != wanted:
            found.append("job if is not !cancelled() conjoined with both failure results")
    if "GH_REPO: ${{ github.repository }}" not in job and "actions/checkout@" not in job:
        found.append("explain job does not set GH_REPO or check out the repo")
    if "GH_TOKEN: ${{ secrets.GITHUB_TOKEN }}" not in job:
        found.append("explain job does not set GH_TOKEN from secrets.GITHUB_TOKEN")
    if re.search(r"^    strategy:\s*$", job, re.M) or re.search(r"^\s+matrix:\s*$", job, re.M):
        found.append("explain job uses a matrix")
    if "base_url" in job:
        found.append("explain job sets base_url")
    if "--log-failed" in job:
        found.append("explain job uses --log-failed")
    if re.search(r"pull-requests:\s*write", job) or re.search(r"issues:\s*write", job):
        found.append("explain job grants pull-requests: write or issues: write")
    if "gh pr comment" in job or "gh issue comment" in job:
        found.append("explain job comments on a pull request or issue")
    if job.count(PIN) < 2:
        found.append("explain job has fewer than two pinned model steps")

    blocks = steps_of(job)
    by_id = {step_id(block): block for block in blocks if step_id(block)}
    ids = [step_id(block) for block in blocks if step_id(block)]
    positions = []
    for wanted in LEG_ORDER:
        if wanted not in ids:
            found.append(f"missing step id {wanted}")
        else:
            positions.append(ids.index(wanted))
    if len(positions) == len(LEG_ORDER) and positions != sorted(positions):
        found.append("step order is not log_test, model_test, log_gates, model_gates, summary")

    model_blocks = [
        block
        for block in blocks
        if re.search(r"^        uses:\s*" + re.escape(PIN) + r"(?:\s|$)", block, re.M)
    ]
    if len(model_blocks) < 2:
        found.append("fewer than two model steps")
    model_ids: list[str] = []
    prompts: list[str] = []
    for block in model_blocks:
        sid = step_id(block)
        if not sid:
            found.append("model step missing an id")
        elif sid in model_ids:
            found.append("model step ids are not distinct")
        else:
            model_ids.append(sid)
        if not has_continue(block):
            found.append(f"{sid or 'model step'} missing continue-on-error: true")
        if not sid:
            continue
        expr = step_if(block)
        if "!cancelled()" not in expr:
            found.append(f"{sid} if lacks !cancelled()")
        if "env.LLM_ACTION_API_KEY" not in expr:
            found.append(f"{sid} if does not gate on env.LLM_ACTION_API_KEY")
        if "secrets." in expr:
            found.append(f"{sid} if reads secrets.")
        found_prompts = re.findall(r"^          input_prompt:\s*(.+?)\s*$", block, re.M)
        if not found_prompts or "input_prompt: |" in block:
            found.append(f"{sid} input_prompt is not a bare runner.temp path")
        for prompt in found_prompts:
            prompts.append(prompt)
            if "file://" in prompt or PROMPT.fullmatch(prompt) is None:
                found.append(f"{sid} input_prompt is not a bare runner.temp path: {prompt}")
    if len(prompts) >= 2 and len(set(prompts)) < 2:
        found.append("model steps share one input_prompt path")

    for sid in ("log_test", "log_gates"):
        block = by_id.get(sid)
        if block is None:
            continue
        if not has_continue(block):
            found.append(f"{sid} missing continue-on-error: true")
        if "!cancelled()" not in step_if(block):
            found.append(f"{sid} if lacks !cancelled()")
        if '.replace("{{", "")' not in block or '.replace("}}", "")' not in block:
            found.append(f"{sid} does not strip template delimiters")
        if 'while "{{" in body or "}}" in body:' not in block:
            found.append(f"{sid} strips template delimiters only once")
        if "--allow-escape-sequences" not in block or "actions/jobs/" not in block:
            found.append(f"{sid} does not read the job log API")

    summary = by_id.get("summary")
    if summary is not None:
        if ".conclusion" in summary:
            found.append("summary reads .conclusion")
        for outcome in ("steps.model_test.outcome", "steps.model_gates.outcome"):
            if outcome not in summary:
                found.append(f"summary does not read {outcome}")
        if "always()" not in step_if(summary):
            found.append("summary if is not always()")
    return found


GOOD = """\
jobs:
  explain:
    name: Explain CI failure
    needs: [test, gates]
    if: ${{ !cancelled() && (needs.test.result == 'failure' || needs.gates.result == 'failure') }}
    env:
      GH_TOKEN: ${{ secrets.GITHUB_TOKEN }}
      GH_REPO: ${{ github.repository }}
    steps:
      - name: Read test log
        id: log_test
        if: ${{ !cancelled() && needs.test.result == 'failure' }}
        continue-on-error: true
        run: |
          gh api --allow-escape-sequences "repos/$GITHUB_REPOSITORY/actions/jobs/$id/logs"
          while "{{" in body or "}}" in body:
          .replace("{{", "").replace("}}", "")
      - name: Model test
        id: model_test
        if: ${{ !cancelled() && env.LLM_ACTION_API_KEY != '' }}
        continue-on-error: true
        uses: appleboy/LLM-action@775201178d54d7e5c627860a5b61f347da9c65cf # v1.4.0
        with:
          input_prompt: ${{ runner.temp }}/test-log.txt
      - name: Read gates log
        id: log_gates
        if: ${{ !cancelled() && needs.gates.result == 'failure' }}
        continue-on-error: true
        run: |
          gh api --allow-escape-sequences "repos/$GITHUB_REPOSITORY/actions/jobs/$id/logs"
          while "{{" in body or "}}" in body:
          .replace("{{", "").replace("}}", "")
      - name: Model gates
        id: model_gates
        if: ${{ !cancelled() && env.LLM_ACTION_API_KEY != '' }}
        continue-on-error: true
        uses: appleboy/LLM-action@775201178d54d7e5c627860a5b61f347da9c65cf # v1.4.0
        with:
          input_prompt: ${{ runner.temp }}/gates-log.txt
      - name: Summary
        id: summary
        if: always()
        run: echo "${{ steps.model_test.outcome }} ${{ steps.model_gates.outcome }}"
"""


def self_test() -> list[str]:
    failed: list[str] = []
    baseline = problems(GOOD)
    if baseline:
        failed.append("fixture should pass: " + "; ".join(baseline))
        return failed
    mutations = {
        "job if success": (
            "if: ${{ !cancelled() && (needs.test.result == 'failure' || needs.gates.result == 'failure') }}",
            "if: ${{ success() && (needs.test.result == 'failure' || needs.gates.result == 'failure') }}",
        ),
        "job if always": (
            "if: ${{ !cancelled() && (needs.test.result == 'failure' || needs.gates.result == 'failure') }}",
            "if: ${{ always() && (needs.test.result == 'failure' || needs.gates.result == 'failure') }}",
        ),
        "job if no status": (
            "if: ${{ !cancelled() && (needs.test.result == 'failure' || needs.gates.result == 'failure') }}",
            "if: ${{ needs.test.result == 'failure' || needs.gates.result == 'failure' }}",
        ),
        "leg if no status": (
            "if: ${{ !cancelled() && needs.test.result == 'failure' }}",
            "if: ${{ needs.test.result == 'failure' }}",
        ),
        "log continue": (
            "        id: log_gates\n        if: ${{ !cancelled() && needs.gates.result == 'failure' }}\n        continue-on-error: true",
            "        id: log_gates\n        if: ${{ !cancelled() && needs.gates.result == 'failure' }}",
        ),
        "model continue": (
            "        id: model_test\n        if: ${{ !cancelled() && env.LLM_ACTION_API_KEY != '' }}\n        continue-on-error: true",
            "        id: model_test\n        if: ${{ !cancelled() && env.LLM_ACTION_API_KEY != '' }}",
        ),
        "model secrets": (
            "if: ${{ !cancelled() && env.LLM_ACTION_API_KEY != '' }}",
            "if: ${{ !cancelled() && secrets.LLM_ACTION_API_KEY != '' }}",
        ),
        "conclusion": (
            "steps.model_test.outcome",
            "steps.model_test.conclusion",
        ),
        "file prefix": (
            "input_prompt: ${{ runner.temp }}/test-log.txt",
            "input_prompt: file://${{ runner.temp }}/test-log.txt",
        ),
        "log-failed": (
            "gh api --allow-escape-sequences",
            "gh run view --log-failed",
        ),
        "one model": (
            "      - name: Model gates\n        id: model_gates\n        if: ${{ !cancelled() && env.LLM_ACTION_API_KEY != '' }}\n        continue-on-error: true\n        uses: appleboy/LLM-action@775201178d54d7e5c627860a5b61f347da9c65cf # v1.4.0\n        with:\n          input_prompt: ${{ runner.temp }}/gates-log.txt\n",
            "",
        ),
        "no strip": (
            '.replace("{{", "").replace("}}", "")',
            '.replace("[[", "")',
        ),
        "job if disjoined": (
            "!cancelled() && (",
            "!cancelled() || (",
        ),
        "one pass": (
            'while "{{" in body or "}}" in body:\n',
            "",
        ),
        "model step no id": (
            "      - name: Model gates\n",
            "      - name: Extra model\n        uses: appleboy/LLM-action@775201178d54d7e5c627860a5b61f347da9c65cf # v1.4.0\n      - name: Model gates\n",
        ),
    }
    for label, (old, new) in mutations.items():
        if old not in GOOD:
            failed.append(f"{label}: fixture text missing")
            continue
        if label == "no strip":
            mutated = GOOD.replace(old, new, 1)
        elif label == "model secrets":
            mutated = GOOD.replace(old, new, 1)
        else:
            mutated = GOOD.replace(old, new, 1)
        if not problems(mutated):
            failed.append(f"{label}: mutation was accepted")
    return failed


def main() -> int:
    failed = self_test()
    if failed:
        print("\n".join(failed), file=sys.stderr)
        return 1
    text = WORKFLOW.read_text(encoding="utf-8")
    found = problems(text)
    if found:
        print("\n".join(found), file=sys.stderr)
        return 1
    print("ci explainer structure tests passed")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
