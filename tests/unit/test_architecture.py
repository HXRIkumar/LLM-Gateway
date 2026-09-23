from conduit.architecture import REQUEST_LIFECYCLE, format_request_lifecycle
from conduit.cli import main


def test_request_lifecycle_explains_every_stage_and_failure() -> None:
    summary = format_request_lifecycle()

    assert len(REQUEST_LIFECYCLE) == 7
    for stage in REQUEST_LIFECYCLE:
        assert stage.name in summary
        assert stage.failure_behavior in summary


def test_architecture_cli_needs_no_running_dependencies(capsys) -> None:
    exit_code = main(["architecture"])

    assert exit_code == 0
    output = capsys.readouterr().out
    assert "Conduit request lifecycle" in output
    assert "Authenticate" in output
    assert "Preflight policy" in output
    assert "Account and observe" in output
    assert "Respond" in output
