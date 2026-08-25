// ─────────────────────────────────────────────────────────────────────────────
// telegram-control-chat — CI
//
// Follows the same model as s-erp-ui and jenkins-nb/docs/ci-cd-implementation-plan.md:
//
//   Pull request → master   Full validation + AI review
//   Push to master          The same validation, re-run on the merged result
//
// Unlike s-erp-ui there is no deploy path, and that is a decision rather than an
// omission. This app runs as systemd --user units on the machine it controls —
// the PC agent has to run there, because containerising it would cut it off from
// the processes, screen and files it exists to inspect. So the pipeline
// validates and stops. `.ci/config.yml` carries deployment.enabled: false to
// say so in one place.
//
// Commands come from .ci/config.yml, not from here.
// ─────────────────────────────────────────────────────────────────────────────

@Library('nb-pipeline') _

// Declared without `def` on purpose: that makes them binding properties, which
// the config() helper below can assign to. A `def` here would scope them to the
// run method and the helper's assignment would silently go nowhere.
cfg = null
results = []

/**
 * The config, loading it if this build has not seen it yet.
 *
 * "Restart from Stage" replays a pipeline from an arbitrary stage and skips
 * every earlier one, Initialize included — so `cfg` is null in exactly the
 * stages that need it. Reading it through here means any stage can be the
 * restart point.
 *
 * Learned from PR-1 build #2: a restart at "AI review" skipped Initialize, and
 * the next stage died with
 *   java.lang.NullPointerException: Cannot get property 'commands' on null object
 * which turned an advisory AI-review failure into a red build and a red PR.
 */
def config() {
  if (cfg == null) {
    echo 'Loading .ci/config.yml (this stage did not run Initialize)'
    cfg = ciConfig()
  }
  return cfg
}

pipeline {
  agent { label 'docker' }

  options {
    timeout(time: 45, unit: 'MINUTES')
    timestamps()
    ansiColor('xterm')
    // A superseded PR commit should not keep burning an executor. On master
    // this is false: there is nothing to abort mid-flight, but a trunk build
    // that vanishes leaves no record of whether the merge was sound.
    //
    // `env.CHANGE_ID != null`, NOT `env.CHANGE_ID as Boolean`: on a branch build
    // CHANGE_ID is null, and Groovy's `null as Boolean` yields null rather than
    // false, which fails the build outright with
    //   Could not instantiate {abortPrevious=null} for DisableConcurrentBuildsJobProperty
    disableConcurrentBuilds(abortPrevious: env.CHANGE_ID != null)
    buildDiscarder(logRotator(numToKeepStr: '30', artifactNumToKeepStr: '10'))
    skipDefaultCheckout(false)
  }

  environment {
    APP_NAME = 'telegram-control-chat'
    // Keeps the module cache off the workspace, which is wiped between builds.
    // Without this every build re-downloads modernc.org/sqlite and friends.
    GOPATH      = '/home/jenkins/go'
    GOFLAGS     = '-mod=mod'
    GOTOOLCHAIN = 'local'
    // The race detector needs cgo and the agent has no C toolchain; the tests
    // run without it here and with it locally via `make race`. Being explicit
    // stops a future `go test -race` from failing in a confusing way.
    CGO_ENABLED = '0'
  }

  stages {

    stage('Initialize') {
      steps {
        script {
          config()

          currentBuild.displayName = "#${BUILD_NUMBER} ${env.GIT_COMMIT?.take(7)}"
          currentBuild.description = env.CHANGE_ID
              ? "PR #${env.CHANGE_ID} → ${env.CHANGE_TARGET}"
              : "branch ${env.BRANCH_NAME}"

          // Metadata comes from plugin-provided env vars, never from anything a
          // PR author can inject into a shell command.
          echo """
            |Repository : ${env.GIT_URL}
            |Branch     : ${env.BRANCH_NAME}
            |Commit     : ${env.GIT_COMMIT}
            |PR         : ${env.CHANGE_ID ?: '(none)'} ${env.CHANGE_ID ? "by ${env.CHANGE_AUTHOR}" : ''}
            |Target     : ${env.CHANGE_TARGET ?: '(n/a)'}
            |Deploy     : disabled — this app ships as systemd units, not images
          """.stripMargin()

          if (env.CHANGE_ID) {
            githubStatus('CI / PR Quality Gate', 'pending', 'Validation running')
          }

          // Only validate PRs aimed at the trunk. A PR between two feature
          // branches is not what this gate is for, and reporting a status on it
          // would imply a guarantee that was never checked.
          if (env.CHANGE_ID && env.CHANGE_TARGET != config().deployment.branch) {
            currentBuild.result = 'NOT_BUILT'
            error("PR targets '${env.CHANGE_TARGET}', not '${config().deployment.branch}' — not validated by this pipeline")
          }

          sh 'go version && go env GOPATH GOCACHE'
        }
      }
    }

    stage('Install dependencies') {
      steps {
        script {
          def r = ciStage(name: 'Install', command: config().commands.install, timeout: 10)
          if (r.status == 'FAIL') {
            error 'Module download failed — nothing downstream can be trusted'
          }
        }
      }
    }

    // Cheap checks first: no reason to spend fifteen minutes on SonarQube for a
    // branch that does not compile.
    stage('Static checks') {
      parallel {
        stage('Lint') {
          steps { script { results << ciStage(name: 'Lint', command: config().commands.lint, timeout: 10) } }
        }
        stage('Build & vet') {
          steps { script { results << ciStage(name: 'Type check', command: config().commands.typecheck, timeout: 15) } }
        }
      }
    }

    stage('Tests & coverage') {
      steps {
        script {
          results << ciStage(name: 'Tests',
                             command: config().commands.coverage ?: config().commands.test,
                             junit: 'reports/junit/*.xml',
                             timeout: 20)
          // New-code coverage: judged against the branch this change targets, so
          // a PR is measured on the lines it actually touched. The Cobertura
          // file comes from gocover-cobertura in .ci/test.sh.
          results << coverageReport(cobertura: 'coverage/cobertura-coverage.xml',
                                    baseBranch: env.CHANGE_TARGET ?: config().deployment.branch,
                                    minimum: config().coverage.minimum)
        }
      }
    }

    // Independent of one another and all slow — run them together.
    stage('Analysis') {
      parallel {
        stage('Semgrep') {
          when { expression { config().quality?.semgrep } }
          // p/golang rather than p/default: this repository is entirely Go, and
          // the language ruleset carries the checks that matter here — command
          // injection, path traversal, unsafe exec — which is most of what this
          // codebase is defending against in the first place.
          steps { script { results << semgrepScan(config: 'p/golang') } }
        }
        stage('Dependencies') {
          when { expression { config().quality?.dependency_scan } }
          steps { script { results << depScan(runtime: config().runtime.type) } }
        }
        stage('SonarQube') {
          when {
            allOf {
              expression { config().quality?.sonarqube }
              expression { env.CHANGE_ID || env.BRANCH_NAME == config().deployment.branch }
            }
          }
          steps { script { results << sonarScan(projectKey: env.APP_NAME) } }
        }
      }
    }

    // PR only. Re-running the AI review on master adds cost without adding a
    // decision — the code was already reviewed on the PR.
    stage('AI review') {
      when { changeRequest() }
      steps { script { results << aiReview() } }
    }

    // Both binaries must actually link. `go build ./...` above compiles every
    // package, but only this proves the two commands produce runnable outputs,
    // which is what anyone installing this repository ends up doing.
    stage('Build binaries') {
      steps {
        script {
          results << ciStage(name: 'Build', command: config().commands.build, timeout: 10)
          sh 'ls -la bin/ || true'
        }
      }
    }

    // One place decides pass/fail, from every collected result.
    stage('Quality gate') {
      steps { script { ciReport(config: config(), results: results) } }
    }
  }

  post {
    always {
      archiveArtifacts artifacts: 'reports/**, coverage/**', allowEmptyArchive: true

      // An ABORTED build must NOT clean the workspace.
      //
      // disableConcurrentBuilds(abortPrevious) kills the previous PR build when
      // a new commit lands, and every build of this job shares ONE bind-mounted
      // workspace path (AGENT_WORKSPACE in jenkins-nb) — so the dying build's
      // cleanup deletes files out from under the build that superseded it.
      // s-erp-ui hit exactly this: a stage failed with "Script not found"
      // because package.json had been deleted between two stages of the same run.
      script {
        if (currentBuild.result in ['ABORTED', 'NOT_BUILT']) {
          echo 'Superseded build — leaving the workspace alone so the build ' +
               'that replaced it keeps its files. The next build cleans up.'
        } else {
          cleanWs(deleteDirs: true, notFailBuild: true, disableDeferredWipeout: true)
        }
      }
    }
    success {
      script {
        if (env.CHANGE_ID) {
          githubStatus('CI / PR Quality Gate', 'success', 'All checks passed')
        }
      }
    }
    failure {
      script {
        if (env.CHANGE_ID) {
          githubStatus('CI / PR Quality Gate', 'failure', 'Pipeline failed — see the build log')
        } else {
          // env.BRANCH_NAME, not BRANCH_NAME: inside a post block the
          // environment is not in the script binding, and the bare name throws
          // MissingPropertyException while handling another failure.
          echo "${env.BRANCH_NAME} build failed — nothing was deployed, because " +
               "this pipeline does not deploy."
        }
      }
    }
  }
}
