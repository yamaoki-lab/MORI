"""プルリクエストの更新でファイルが変更されておらず, 直前の head が成功している場合に, check ジョブの残りをスキップする."""

import json
import os
import subprocess
import urllib.request


def decide(event, checkout_tree, get):
    """スキップするかどうかと, その理由を返す. get は REST API からこのリポジトリの 1 つのパスを読み取る."""
    if event["action"] != "synchronize":
        return False, "開いているプルリクエストの更新ではない"
    before = event["before"]
    old = get(f"/git/commits/{before}")["tree"]["sha"]
    new = get(f"/git/commits/{event['pull_request']['head']['sha']}")["tree"]["sha"]
    print(f"before={old} after={new} checkout={checkout_tree}")
    if old != new:
        return False, "ファイルが変更された"
    # チェックアウトされるのは base とのマージ結果なので, head が base より遅れている場合は head と異なる.
    if checkout_tree != new:
        return False, "base とのマージ結果が head と異なる"
    runs = get(f"/commits/{before}/check-runs?check_name=check")["check_runs"]
    if [(run["app"]["slug"], run["conclusion"]) for run in runs] != [("github-actions", "success")]:
        return False, "直前の head で check が成功していない"
    return True, "同じファイルで直前の head の check が成功している"


def main():
    def get(path):
        request = urllib.request.Request(
            f"{os.environ['GITHUB_API_URL']}/repos/{os.environ['GITHUB_REPOSITORY']}{path}",
            headers={"Authorization": f"Bearer {os.environ['GITHUB_TOKEN']}"},
        )
        with urllib.request.urlopen(request, timeout=5) as response:
            return json.load(response)

    with open(os.environ["GITHUB_EVENT_PATH"]) as file:
        event = json.load(file)
    tree = subprocess.check_output(["git", "rev-parse", "HEAD^{tree}"], text=True).strip()
    skip, reason = decide(event, tree, get)
    print("スキップ:" if skip else "実行:", reason)
    if skip:
        with open(os.environ["GITHUB_OUTPUT"], "a") as output:
            output.write("skip=true\n")


if __name__ == "__main__":
    main()
