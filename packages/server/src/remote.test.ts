import { describe, expect, it } from 'vitest'
import { projectArgumentsToRemote } from './remote'
import { renderServiceUnit, renderStartScript } from './service'

describe('projectArgumentsToRemote', () => {
  it('rewrites the instance root inside JVM arguments', () => {
    const args = [
      'java',
      '-cp',
      '/local/root/libraries/a.jar:/local/root/versions/1.21.4/1.21.4.jar',
      '-jar',
      '/local/root/libraries/server.jar',
    ]
    expect(projectArgumentsToRemote(args, '/local/root', '/srv/xmcl')).toEqual([
      'java',
      '-cp',
      '/srv/xmcl/libraries/a.jar:/srv/xmcl/versions/1.21.4/1.21.4.jar',
      '-jar',
      '/srv/xmcl/libraries/server.jar',
    ])
  })

  it('only rewrites complete path segments', () => {
    expect(projectArgumentsToRemote(['/local/root2/x'], '/local/root', '/srv/xmcl')).toEqual([
      '/local/root2/x',
    ])
  })

  it('leaves unrelated arguments alone', () => {
    expect(projectArgumentsToRemote(['java', '-Xmx2G', 'nogui'], '/local/root', '/srv/xmcl')).toEqual([
      'java',
      '-Xmx2G',
      'nogui',
    ])
  })

  it('normalizes Windows separators on a matched path', () => {
    expect(
      projectArgumentsToRemote(['-cp', 'C:\\work\\root\\libraries\\a.jar'], 'C:\\work\\root', '/srv/xmcl'),
    ).toEqual(['-cp', '/srv/xmcl/libraries/a.jar'])
  })

  it('ignores a trailing separator on either root', () => {
    expect(projectArgumentsToRemote(['/local/root/a'], '/local/root/', '/srv/xmcl/')).toEqual([
      '/srv/xmcl/a',
    ])
  })
})

describe('renderServiceUnit', () => {
  it('points the unit at the server directory and start script', () => {
    const unit = renderServiceUnit({
      description: 'XMCL Minecraft server (/srv/xmcl)',
      workingDirectory: '/srv/xmcl/server',
      execStart: '/srv/xmcl/server/start.sh',
    })
    expect(unit).toContain('WorkingDirectory=/srv/xmcl/server')
    expect(unit).toContain('ExecStart=/bin/sh "/srv/xmcl/server/start.sh"')
    expect(unit).toContain('WantedBy=default.target')
    expect(unit).toContain('Restart=on-failure')
  })
})

describe('renderStartScript', () => {
  it('quotes the working directory and every argument', () => {
    const script = renderStartScript(['java', '-cp', "/srv/it's/a.jar"], "/srv/it's")
    expect(script.split('\n')[0]).toBe('#!/bin/sh')
    expect(script).toContain(`cd '/srv/it'\\''s' || exit 1`)
    expect(script).toContain(`exec 'java' '-cp' '/srv/it'\\''s/a.jar'`)
  })
})
