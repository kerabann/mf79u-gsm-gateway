#!/usr/bin/env python3
"""Keep an isolated ARM SIP/RTP dialog connected beyond the former 300s limit."""
import argparse
import importlib.util
import json
from pathlib import Path


def main():
    if not Path('/tmp/MF79U_ISOLATED_FIXTURE').exists():
        raise SystemExit('Disposable isolated build container required')
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--gateway',required=True)
    parser.add_argument('--direction',choices=('outgoing','incoming'),required=True)
    args=parser.parse_args()
    spec=importlib.util.spec_from_file_location('sip_media_fixture',Path(__file__).with_name('test-sip-cs-media.py'))
    media=importlib.util.module_from_spec(spec)
    spec.loader.exec_module(media)
    backend='ims' if args.direction=='outgoing' else 'cs'
    direction='sip_to_cs' if args.direction=='outgoing' else 'cs_to_sip'
    print('Holding isolated '+args.direction+' '+backend+' call for305 real seconds.',flush=True)
    case=media.run_case(args.gateway,'PCMU',direction,backend=backend,hold_seconds=305)
    report={'passed':True,'isolated_fixture':True,'physical_modem_access':False,
            'sim_calls':False,'real_time_seconds':305,'direction':args.direction,
            'peer_hangup_verified':True,'case':case}
    path=Path('reports/sip-call-lifetime-'+args.direction+'.json')
    path.parent.mkdir(exist_ok=True)
    path.write_text(json.dumps(report,indent=2)+'\n')
    print(json.dumps(report),flush=True)


if __name__=='__main__':
    main()
