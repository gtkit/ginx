# -*- coding: utf-8 -*-
import json
import sys


def main(candidate):
    try:
        runs = json.load(sys.stdin)["workflow_runs"]
    except (KeyError, TypeError, ValueError):
        sys.stderr.write("无法解析 GitHub Actions 工作流结果\n")
        return 1
    if not isinstance(runs, list) or not runs or not isinstance(runs[0], dict):
        sys.stderr.write("未找到候选提交的 CI 运行\n")
        return 1

    run = runs[0]
    expected = {
        "head_sha": candidate,
        "head_branch": "main",
        "event": "push",
        "status": "completed",
        "conclusion": "success",
    }
    if any(run.get(key) != value for key, value in expected.items()):
        sys.stderr.write("候选提交的 main push CI 尚未成功完成\n")
        return 1
    return 0


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.stderr.write("请传入要校验的候选提交 SHA\n")
        sys.exit(1)
    sys.exit(main(sys.argv[1]))
