#!/usr/bin/env python3
"""Launch the managed all-tenant reviewer with the same runtime as run_review.py."""
import sys
from run_review import main

if __name__ == '__main__':
    sys.exit(main(['--service', *sys.argv[1:]]))
